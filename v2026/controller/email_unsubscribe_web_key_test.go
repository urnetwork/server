package controller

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
	"github.com/urnetwork/server/v2026/session"
)

// A web certificate's key that jwt.yml lists for old sign-in tokens signs no
// unsubscribe link: only the token key does. A mailed link of the token key
// keeps working.
func TestEmailUnsubscribeRefusesALinkSignedWithAWebKey(t *testing.T) {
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

	const userAuth = "reader@synthetic.example"
	networkId := server.NewId()
	newKey, err := defaultEmailUnsubscribeSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []struct {
		name  string
		key   []byte
		works bool
	}{
		{name: "a mailed link of the token key", key: session.Testing_DeriveKey(session.DerivedKeyEmailUnsubscribe, tokenKey), works: true},
		{name: "a new link", key: newKey, works: true},
		{name: "a link of a web key", key: session.Testing_DeriveKey(session.DerivedKeyEmailUnsubscribe, webKey)},
	} {
		token := emailUnsubscribeTestToken(t, link.key, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
		_, _, payload, mac, err := parseEmailUnsubscribeToken(token)
		if err != nil {
			t.Fatal(err)
		}
		if works := verifyEmailUnsubscribeToken(defaultEmailUnsubscribeVerifyKey, payload, mac, userAuth); works != link.works {
			t.Errorf("%s: verified %t, want %t", link.name, works, link.works)
		}
	}
}
