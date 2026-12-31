package onboarding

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

// Writes a new key at keyPath of the synthetic vault, modified at modifyTime.
func writeTokenWebKeyTestKey(t testing.TB, vaultRoot string, keyPath string, curve elliptic.Curve, modifyTime time.Time) *ecdsa.PrivateKey {
	t.Helper()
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
	if err := os.Chtimes(path, modifyTime, modifyTime); err != nil {
		t.Fatal(err)
	}
	return key
}

// A web certificate's key that jwt.yml lists for old sign-in tokens signs no
// landing link: only the token key does. A mailed link of the token key keeps
// opening its page.
func TestParseRefusesALinkSignedWithAnOlderWebKey(t *testing.T) {
	vaultRoot := t.TempDir()
	now := time.Now()
	const tokenKeyPath, webKeyPath, olderWebKeyPath = "jwt/2001.2.6/by_jwt.key", "tls/2001.1.16/test.example/test.example.key", "tls/2001.1.12/test.example/test.example.key"
	tokenKey := writeTokenWebKeyTestKey(t, vaultRoot, tokenKeyPath, elliptic.P384(), now.Add(-18*24*time.Hour))
	writeTokenWebKeyTestKey(t, vaultRoot, webKeyPath, elliptic.P256(), now.Add(-67*24*time.Hour))
	olderWebKey := writeTokenWebKeyTestKey(t, vaultRoot, olderWebKeyPath, elliptic.P256(), now.Add(-72*24*time.Hour))
	defer session.Testing_UseByJwtVault(vaultRoot, tokenKeyPath, webKeyPath, olderWebKeyPath)()

	claims := &TokenClaims{NetworkId: server.NewId(), Step: "test", ExpiresAt: now.Add(time.Hour).Unix()}
	mailed, err := SignToken(session.Testing_DeriveKey(session.DerivedKeyOnboarding, tokenKey), claims)
	if err != nil {
		t.Fatal(err)
	}
	minted, err := NewToken(claims)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"a mailed link of the token key": mailed, "a new link": minted} {
		if parsed, err := Parse(token, now); err != nil || parsed.NetworkId != claims.NetworkId {
			t.Errorf("%s: %v", name, err)
		}
	}
	forged, err := SignToken(session.Testing_DeriveKey(session.DerivedKeyOnboarding, olderWebKey), claims)
	if err != nil {
		t.Fatal(err)
	}
	if parsed, err := Parse(forged, now); err != ErrTokenInvalid || parsed != nil {
		t.Errorf("a link signed with an older web key: %v, want %v", err, ErrTokenInvalid)
	}
}
