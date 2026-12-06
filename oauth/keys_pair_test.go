package oauth

// Tokens under two keys (§7.8; owner decision 821's answer 3; D-TEAM-43): each kid names an RSA-3072 and an ML-DSA-65
// key, a token's alg is PS256+ML-DSA-65 and its signature the two joined, and a verifier needs both. An mcp id token
// for an outside relying party is RS256 by the kid's RSA key alone.

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The token's signature bytes.
func testTokenSignature(t testing.TB, token string) []byte {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a compact JWS: %d parts", len(parts))
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

// The token with its signature replaced.
func testTokenWithSignature(token string, signature []byte) string {
	parts := strings.Split(token, ".")
	return parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// A service token's header and signature: the pair's alg and kid, and the RSA-PSS and ML-DSA-65 signatures joined,
// 384 and 3,309 bytes.
func TestPairTokenForm(t *testing.T) {
	keys := installTestSignerKeys(t)
	token, _, err := MintServiceToken(newTestServiceTokenArgs())
	connect.AssertEqual(t, err, nil)

	header, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[0])
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, strings.Contains(string(header), `"alg":"PS256+ML-DSA-65"`), true)
	connect.AssertEqual(t, strings.Contains(string(header), `"kid":"`+keys.service.Kid+`"`), true)

	signature := testTokenSignature(t, token)
	connect.AssertEqual(t, len(signature), 384+3309)
	connect.AssertEqual(t, len(signature), SignerPairSignatureByteCount)

	signingInput := token[:strings.LastIndex(token, ".")]
	connect.AssertEqual(t, gojwt.SigningMethodPS256.Verify(signingInput, signature[:384], &keys.service.RsaKey.PublicKey), nil)
	connect.AssertEqual(t, mldsa.Verify(keys.service.MlDsaKey.PublicKey(), []byte(signingInput), signature[384:], nil), nil)

	_, err = newTestServiceTokenVerifier(t).Verify(token, "evs")
	connect.AssertEqual(t, err, nil)
}

// One signature true and one false is refused, either way, by every verifier of a pair token; both true passes.
func TestPairTokenNeedsBothSignatures(t *testing.T) {
	keys := installTestSignerKeys(t)
	// a pair of the same set whose halves sign the same input falsely for keys.service
	other := Testing_NewSignerKeyPair(SignerKeySetService)

	token, _, err := MintServiceToken(newTestServiceTokenArgs())
	connect.AssertEqual(t, err, nil)
	signingInput := token[:strings.LastIndex(token, ".")]
	signature := testTokenSignature(t, token)
	otherSignature, err := SigningMethodPair.Sign(signingInput, other)
	connect.AssertEqual(t, err, nil)

	rsaFalse := append(append([]byte{}, otherSignature[:SignerRsaSignatureByteCount]...), signature[SignerRsaSignatureByteCount:]...)
	mlDsaFalse := append(append([]byte{}, signature[:SignerRsaSignatureByteCount]...), otherSignature[SignerRsaSignatureByteCount:]...)
	flipped := func(at int) []byte {
		changed := append([]byte{}, signature...)
		changed[at] ^= 1
		return changed
	}
	verifier := newTestServiceTokenVerifier(t)
	_, err = verifier.Verify(token, "evs")
	connect.AssertEqual(t, err, nil)
	for name, forged := range map[string][]byte{
		"RSA false, ML-DSA true":      rsaFalse,
		"RSA true, ML-DSA false":      mlDsaFalse,
		"an RSA bit flipped":          flipped(10),
		"an ML-DSA bit flipped":       flipped(SignerRsaSignatureByteCount + 10),
		"the RSA signature alone":     signature[:SignerRsaSignatureByteCount],
		"the ML-DSA signature alone":  signature[SignerRsaSignatureByteCount:],
		"the two swapped":             append(append([]byte{}, signature[SignerRsaSignatureByteCount:]...), signature[:SignerRsaSignatureByteCount]...),
		"a byte more":                 append(append([]byte{}, signature...), 0),
		"the other pair's signatures": otherSignature,
	} {
		if _, err := verifier.Verify(testTokenWithSignature(token, forged), "evs"); !errors.Is(err, ErrInvalidServiceToken) {
			t.Errorf("%s: %v", name, err)
		}
		if err := SigningMethodPair.Verify(signingInput, forged, keys.service.PairPublicKey()); err == nil {
			t.Errorf("%s: the method verified", name)
		}
	}

	// the same either way for an issuer-side verifier: an admin token
	adminToken, _, err := MintAdminToken(&MintAdminTokenArgs{
		NetworkId: server.NewId(), MemberId: server.NewId(), Scopes: []string{UrcliScopeAuthKeys},
		Jkt: "jkt", Cmd: "c", Duration: time.Hour,
	})
	connect.AssertEqual(t, err, nil)
	_, err = VerifyAdminToken(adminToken)
	connect.AssertEqual(t, err, nil)
	adminInput := adminToken[:strings.LastIndex(adminToken, ".")]
	adminSignature := testTokenSignature(t, adminToken)
	otherAdmin := Testing_NewSignerKeyPair(SignerKeySetAdmin)
	otherAdminSignature, err := SigningMethodPair.Sign(adminInput, otherAdmin)
	connect.AssertEqual(t, err, nil)
	for name, forged := range map[string][]byte{
		"RSA false, ML-DSA true": append(append([]byte{}, otherAdminSignature[:SignerRsaSignatureByteCount]...), adminSignature[SignerRsaSignatureByteCount:]...),
		"RSA true, ML-DSA false": append(append([]byte{}, adminSignature[:SignerRsaSignatureByteCount]...), otherAdminSignature[SignerRsaSignatureByteCount:]...),
	} {
		if _, err := VerifyAdminToken(testTokenWithSignature(adminToken, forged)); !errors.Is(err, ErrInvalidAdminToken) {
			t.Errorf("an admin token, %s: %v", name, err)
		}
	}
}

// A kid the verifier does not hold, a kid of the same set naming another pair, and no kid are refused.
func TestPairTokenWrongKidRefuses(t *testing.T) {
	keys := installTestSignerKeys(t)
	older := Testing_NewSignerKeyPair(SignerKeySetService)
	t.Cleanup(Testing_SetSignerKeys(keys.service, older, keys.mcp, keys.admin, keys.id, keys.charge, keys.revocation))
	verifier := newTestServiceTokenVerifier(t)

	claims := func() *ServiceTokenClaims {
		return &ServiceTokenClaims{
			NetworkId: server.NewId(),
			ClientId:  server.NewId(),
			RegisteredClaims: gojwt.RegisteredClaims{
				Issuer:    Issuer(),
				Audience:  gojwt.ClaimStrings{"evs"},
				IssuedAt:  gojwt.NewNumericDate(server.NowUtc()),
				ExpiresAt: gojwt.NewNumericDate(server.NowUtc().Add(time.Minute)),
			},
		}
	}
	sign := func(key *SignerKey, kid any) string {
		token := gojwt.NewWithClaims(SigningMethodPair, claims())
		if kid != nil {
			token.Header["kid"] = kid
		}
		signed, err := token.SignedString(key)
		connect.AssertEqual(t, err, nil)
		return signed
	}

	_, err := verifier.Verify(sign(keys.service, keys.service.Kid), "evs")
	connect.AssertEqual(t, err, nil)
	_, err = verifier.Verify(sign(older, older.Kid), "evs")
	connect.AssertEqual(t, err, nil)

	unknown := Testing_NewSignerKeyPair(SignerKeySetService)
	for name, token := range map[string]string{
		"another listed pair's kid":    sign(keys.service, older.Kid),
		"the newer kid, the older key": sign(older, keys.service.Kid),
		"an unlisted kid":              sign(unknown, unknown.Kid),
		"no kid":                       sign(keys.service, nil),
		"a kid that is no string":      sign(keys.service, 7),
		"the svc- ES256 key's kid":     sign(keys.service, keys.revocation.Kid),
	} {
		if _, err := verifier.Verify(token, "evs"); !errors.Is(err, ErrInvalidServiceToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A verifier takes the pair's alg alone: ES256 under the svc- set's own ES256 key, PS256 alone and RS256 by the pair's
// RSA key are each refused, and an mcp id token (RS256) is no access token while an access token is no id token.
func TestPairTokenAlgAlone(t *testing.T) {
	keys := installTestSignerKeys(t)
	verifier := newTestServiceTokenVerifier(t)
	claims := &ServiceTokenClaims{
		NetworkId: server.NewId(),
		ClientId:  server.NewId(),
		RegisteredClaims: gojwt.RegisteredClaims{
			Issuer:    Issuer(),
			Audience:  gojwt.ClaimStrings{"evs"},
			IssuedAt:  gojwt.NewNumericDate(server.NowUtc()),
			ExpiresAt: gojwt.NewNumericDate(server.NowUtc().Add(time.Minute)),
		},
	}
	signWith := func(method gojwt.SigningMethod, kid string, key any) string {
		token := gojwt.NewWithClaims(method, claims)
		token.Header["kid"] = kid
		signed, err := token.SignedString(key)
		connect.AssertEqual(t, err, nil)
		return signed
	}
	for name, token := range map[string]string{
		"ES256 by the svc- ES256 key": signWith(gojwt.SigningMethodES256, keys.revocation.Kid, keys.revocation.PrivateKey),
		"PS256 by the pair's RSA key": signWith(gojwt.SigningMethodPS256, keys.service.Kid, keys.service.RsaKey),
		"RS256 by the pair's RSA key": signWith(gojwt.SigningMethodRS256, keys.service.Kid, keys.service.RsaKey),
	} {
		if _, err := verifier.Verify(token, "evs"); !errors.Is(err, ErrInvalidServiceToken) {
			t.Errorf("%s: %v", name, err)
		}
	}

	accessToken, _, err := MintAccessToken(&MintAccessTokenArgs{
		UserId:    server.NewId(),
		NetworkId: server.NewId(),
		ClientId:  "https://client.example/mcp",
		Audience:  "https://client.example/mcp",
		Scopes:    []string{ScopeMcpRead},
	})
	connect.AssertEqual(t, err, nil)
	_, err = VerifyAccessToken(accessToken, "https://client.example/mcp")
	connect.AssertEqual(t, err, nil)
	_, err = VerifyIdToken(accessToken, "https://client.example/mcp")
	connect.AssertEqual(t, err != nil, true)

	idToken, err := MintIdToken(&MintIdTokenArgs{
		UserId:    server.NewId(),
		NetworkId: server.NewId(),
		ClientId:  "https://client.example/mcp",
		Nonce:     "n",
	})
	connect.AssertEqual(t, err, nil)
	_, err = VerifyIdToken(idToken, "https://client.example/mcp")
	connect.AssertEqual(t, err, nil)
	_, err = VerifyAccessTokenAnyResource(idToken)
	connect.AssertEqual(t, err != nil, true)
}

// An mcp id token is what a standard library checks: RS256 by the RSA key the mcp jwks publishes, n and e alone.
func TestPairIdTokenIsStandardRs256(t *testing.T) {
	keys := installTestSignerKeys(t)
	idToken, err := MintIdToken(&MintIdTokenArgs{
		UserId:   server.NewId(),
		ClientId: "https://client.example/mcp",
	})
	connect.AssertEqual(t, err, nil)

	jwks := Jwks()
	connect.AssertEqual(t, len(jwks.Keys), 1)
	jwk := jwks.Keys[0]
	connect.AssertEqual(t, jwk.Kid, keys.mcp.Kid)
	connect.AssertEqual(t, jwk.Kty, "RSA")
	connect.AssertEqual(t, jwk.Alg, "RS256")
	connect.AssertEqual(t, jwk.Pub, "")
	n, err := base64.RawURLEncoding.DecodeString(jwk.N)
	connect.AssertEqual(t, err, nil)
	e, err := base64.RawURLEncoding.DecodeString(jwk.E)
	connect.AssertEqual(t, err, nil)
	publicKey := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}

	parsed, err := gojwt.Parse(idToken, func(token *gojwt.Token) (any, error) {
		if token.Header["kid"] != jwk.Kid {
			return nil, errors.New("kid")
		}
		return publicKey, nil
	}, gojwt.WithValidMethods([]string{"RS256"}))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, parsed.Valid, true)
	connect.AssertEqual(t, ServerMetadata().IdTokenSigningAlgValuesSupported, []string{"RS256"})
}

// A set's jwks lists each pair as one jwk, its RSA key with its ML-DSA-65 key in pub, and a verifier made from it
// takes only keys whose kid is their pair's thumbprint.
func TestPairJwks(t *testing.T) {
	keys := installTestSignerKeys(t)
	jwks := PublicJwks(SignerKeySetService)
	connect.AssertEqual(t, len(jwks.Keys), 2)
	pair := jwks.Keys[0]
	connect.AssertEqual(t, pair.Kid, keys.service.Kid)
	connect.AssertEqual(t, pair.Kty, "RSA")
	connect.AssertEqual(t, pair.Alg, "PS256+ML-DSA-65")
	pub, err := base64.RawURLEncoding.DecodeString(pair.Pub)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(pub), 1952)
	publicKey, err := pair.PairPublicKey()
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, publicKey.Rsa.Equal(&keys.service.RsaKey.PublicKey), true)
	connect.AssertEqual(t, publicKey.MlDsa.Equal(keys.service.MlDsaKey.PublicKey()), true)
	// the svc- set's ES256 key, for rev/ objects until sig-token-verify
	connect.AssertEqual(t, jwks.Keys[1].Kid, keys.revocation.Kid)
	connect.AssertEqual(t, jwks.Keys[1].Alg, "ES256")

	// another pair's ML-DSA key under this kid
	swapped := *pair
	swapped.Pub = NewSignerPairJwk(Testing_NewSignerKeyPair(SignerKeySetService).PairPublicKey()).Pub
	// the pair's alg dropped to the RSA key's
	ps256 := *pair
	ps256.Alg = "PS256"
	noPub := *pair
	noPub.Pub = ""
	for name, jwk := range map[string]*Jwk{"a swapped ML-DSA key": &swapped, "alg PS256": &ps256, "no ML-DSA key": &noPub} {
		if _, err := NewServiceTokenVerifier(&PublicJwksDocument{Issuer: testIssuer, Keys: []*Jwk{jwk}}); err == nil {
			t.Errorf("%s: a verifier was made", name)
		}
	}
}

// pem of the keys as `warpctl oauth keygen` writes a pair's file: two PKCS #8 blocks, RSA first.
func testPairPem(t testing.TB, rsaKey any, mlDsaKey any) []byte {
	t.Helper()
	out := []byte{}
	for _, key := range []any{rsaKey, mlDsaKey} {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})...)
	}
	return out
}

// auth.yml's entry and its file: a pair loads under its thumbprint's kid in its set; a drifted kid, a key of the
// wrong size or kind, a missing block and an ES256 key where its set takes none are refused.
func TestPairKeyFile(t *testing.T) {
	key := Testing_NewSignerKeyPair(SignerKeySetAdmin)
	file := testPairPem(t, key.RsaKey, key.MlDsaKey)

	loaded, err := parseSignerKey(&signerKeyConfig{Kid: key.Kid, Alg: SignerAlgPair, Path: "adm.pem"}, file)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, loaded.Set, SignerKeySetAdmin)
	connect.AssertEqual(t, loaded.RsaKey.Equal(key.RsaKey), true)
	connect.AssertEqual(t, loaded.MlDsaKey.Equal(key.MlDsaKey), true)

	other := Testing_NewSignerKeyPair(SignerKeySetAdmin)
	small, err := rsa.GenerateKey(rand.Reader, 2048)
	connect.AssertEqual(t, err, nil)
	mlDsa44, err := mldsa.GenerateKey(mldsa.MLDSA44())
	connect.AssertEqual(t, err, nil)
	es256 := Testing_NewSignerKeyEs256(SignerKeySetAdmin)
	es256Der, err := x509.MarshalPKCS8PrivateKey(es256.PrivateKey)
	connect.AssertEqual(t, err, nil)
	es256Pem := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: es256Der})

	for name, entry := range map[string]struct {
		config *signerKeyConfig
		file   []byte
	}{
		"another pair's kid":         {&signerKeyConfig{Kid: other.Kid, Alg: SignerAlgPair}, file},
		"another set's prefix":       {&signerKeyConfig{Kid: "svc-" + strings.TrimPrefix(key.Kid, "adm-"), Alg: SignerAlgPair}, file},
		"an RSA-2048 key":            {&signerKeyConfig{Kid: key.Kid, Alg: SignerAlgPair}, testPairPem(t, small, key.MlDsaKey)},
		"an ML-DSA-44 key":           {&signerKeyConfig{Kid: key.Kid, Alg: SignerAlgPair}, testPairPem(t, key.RsaKey, mlDsa44)},
		"the blocks swapped":         {&signerKeyConfig{Kid: key.Kid, Alg: SignerAlgPair}, testPairPem(t, key.MlDsaKey, key.RsaKey)},
		"the RSA block alone":        {&signerKeyConfig{Kid: key.Kid, Alg: SignerAlgPair}, file[:strings.Index(string(file), "-----END PRIVATE KEY-----")+len("-----END PRIVATE KEY-----\n")]},
		"an ES256 key in adm-":       {&signerKeyConfig{Kid: es256.Kid, Alg: signerAlgEs256}, es256Pem},
		"a pair named ES256":         {&signerKeyConfig{Kid: key.Kid, Alg: signerAlgEs256}, file},
		"an alg no set takes":        {&signerKeyConfig{Kid: key.Kid, Alg: "PS256"}, file},
		"a pair in the chg- set":     {&signerKeyConfig{Kid: "chg-" + strings.TrimPrefix(key.Kid, "adm-"), Alg: SignerAlgPair}, file},
		"an ES256 key in the id set": {&signerKeyConfig{Kid: "id-" + strings.TrimPrefix(es256.Kid, "adm-"), Alg: signerAlgEs256}, es256Pem},
	} {
		if _, err := parseSignerKey(entry.config, entry.file); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}

	// the svc- set takes an ES256 key beside its pair, for rev/ objects until sig-token-verify
	revocation := Testing_NewSignerKeyEs256(SignerKeySetService)
	revocationDer, err := x509.MarshalPKCS8PrivateKey(revocation.PrivateKey)
	connect.AssertEqual(t, err, nil)
	_, err = parseSignerKey(&signerKeyConfig{Kid: revocation.Kid, Alg: signerAlgEs256}, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: revocationDer}))
	connect.AssertEqual(t, err, nil)
}

// A 6 KB token passes through the test front: an HTTP server whose request header limit is the lb's 16 KiB header
// line (DESIGN §19) takes a service token of 64 repo scopes as its bearer, and the service's verifier passes it.
func TestPairTokenPassesTheTestFront(t *testing.T) {
	installTestSignerKeys(t)
	verifier := newTestServiceTokenVerifier(t)
	args := newTestServiceTokenArgs()
	args.Scopes = []string{}
	for range ServiceTokenMaxRepoScopeCount {
		args.Scopes = append(args.Scopes, fmt.Sprintf("repo:%s:rw", server.NewId()))
	}
	token, _, err := MintServiceToken(args)
	connect.AssertEqual(t, err, nil)
	if len(token) < 6*1024 {
		t.Fatalf("a token of %d bytes", len(token))
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	connect.AssertEqual(t, err, nil)
	front := &http.Server{
		MaxHeaderBytes: 16 * 1024,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				http.Error(w, "no bearer", http.StatusUnauthorized)
				return
			}
			if _, err := verifier.Verify(bearer, "evs"); err != nil {
				http.Error(w, "refused", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}),
	}
	served := make(chan error, 1)
	go func() {
		served <- front.Serve(listener)
	}()
	t.Cleanup(func() {
		front.Close()
		<-served
	})

	call := func(bearer string) int {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
		connect.AssertEqual(t, err, nil)
		request.Header.Set("Authorization", "Bearer "+bearer)
		response, err := http.DefaultClient.Do(request)
		connect.AssertEqual(t, err, nil)
		response.Body.Close()
		return response.StatusCode
	}
	connect.AssertEqual(t, call(token), http.StatusNoContent)
	signature := testTokenSignature(t, token)
	signature[SignerRsaSignatureByteCount] ^= 1
	connect.AssertEqual(t, call(testTokenWithSignature(token, signature)), http.StatusUnauthorized)
}
