package handlers

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The evidence indexes are read with a class token that the token key signed.
// A web certificate's key that jwt.yml lists for old sign-in tokens signs none,
// though the token names the bearer's own client.
func TestVerifyEvidenceRefusesAClassTokenSignedWithAWebKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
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
		// a verifier that remembers no token of another test
		previousClass := verifyEvidenceValidatorClass
		verifyEvidenceValidatorClass = session.NewValidatorClassVerifier(16, 16)
		defer func() { verifyEvidenceValidatorClass = previousClass }()

		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "verify-evidence-"+networkId.String(), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "validator", "verify-evidence")
		bearer := session.NewByJwt(networkId, userId, "verify-evidence", false, false).Client(deviceId, clientId).Testing_Sign()
		now := time.Now()
		for _, c := range []struct {
			name   string
			key    *ecdsa.PrivateKey
			reader verifyEvidenceReader
		}{
			{name: "the token key", key: tokenKey, reader: verifyEvidenceReaderValidator},
			{name: "a web key", key: webKey, reader: verifyEvidenceReaderNone},
		} {
			token, err := session.Testing_SignValidatorClass(session.Testing_DeriveKey(session.DerivedKeyValidatorClass, c.key), session.ValidatorClassClaims{
				ClientId: clientId, NetworkId: networkId, Hotkey: "aa", Activation: "bb",
				IssuedAt: now.Unix(), ExpiresAt: now.Add(4 * time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, "https://operator.example/verify/stats", nil)
			request.RemoteAddr = "192.0.2.60:4500"
			request.Header.Set("Authorization", "Bearer "+bearer)
			request.Header.Set(session.ValidatorClassHeader, token)
			if reader, err := verifyEvidenceReaderOf(request); err != nil || reader != c.reader {
				t.Errorf("a class token of %s: reader %d (%v), want %d", c.name, reader, err, c.reader)
			}
		}
	})
}
