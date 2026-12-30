package connect

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
	"github.com/urnetwork/server/v2026/session"
)

// The front charges a request to the validator class only for a class token
// that the token key signed. A web certificate's key that jwt.yml lists for old
// sign-in tokens signs none, though a class token it signed names the client
// itself.
func TestFrontRefusesAValidatorClassSignedWithAWebKey(t *testing.T) {
	vaultRoot := t.TempDir()
	writeKey := func(keyPath string, curve elliptic.Curve, age time.Duration) *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(vaultRoot, "all", keyPath)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		modifyTime := time.Now().Add(-age)
		if err := os.Chtimes(path, modifyTime, modifyTime); err != nil {
			t.Fatal(err)
		}
		return key
	}
	const tokenKeyPath, webKeyPath = "jwt/2001.2.6/by_jwt.key", "tls/2001.1.16/test.example/test.example.key"
	tokenKey := writeKey(tokenKeyPath, elliptic.P384(), 18*24*time.Hour)
	webKey := writeKey(webKeyPath, elliptic.P256(), 67*24*time.Hour)
	defer session.Testing_UseByJwtVault(vaultRoot, tokenKeyPath, webKeyPath)()

	clientId, networkId := server.NewId(), server.NewId()
	parse := &testFrontParse{
		byJwts: map[string]*session.ByJwt{
			"client.token.sig": {NetworkId: networkId, ClientId: &clientId},
		},
	}
	now := time.Now()
	identifier := &frontRequestIdentifier{
		parseByJwt: parse.parse,
		// as the front makes it (frontValidatorClassVerifier)
		validatorClass: session.NewValidatorClassVerifier(16, 16),
		now:            func() time.Time { return now },
	}
	claims := session.ValidatorClassClaims{ClientId: clientId, NetworkId: networkId, Hotkey: "aa", Activation: "bb",
		IssuedAt: now.Unix(), ExpiresAt: now.Add(4 * time.Minute).Unix()}
	sign := func(key *ecdsa.PrivateKey) string {
		token, err := session.Testing_SignValidatorClass(session.Testing_DeriveKey(session.DerivedKeyValidatorClass, key), claims)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	minted, err := session.MintValidatorClass(claims)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		class     string
		validator bool
	}{
		{name: "the token the api mints", class: minted, validator: true},
		{name: "a token the token key signed", class: sign(tokenKey), validator: true},
		{name: "a token a web key signed", class: sign(webKey)},
	} {
		r := newTestFrontIdentityRequest("Bearer client.token.sig")
		r.Header.Set(session.ValidatorClassHeader, c.class)
		identity, identified := identifier.identify(r, nginx.NameClassApi)
		if want := (nginx.LimitIdentity{Id: clientId, Validator: c.validator}); !identified || identity != want {
			t.Errorf("%s: identity %+v %t, want %+v", c.name, identity, identified, want)
		}
	}
}
