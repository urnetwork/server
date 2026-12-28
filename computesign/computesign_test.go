package computesign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Signs for engy alone, with what a case says.
type testReadSigner struct {
	publicKey computeservice.GammaAccountId
	ss58      string
	refusal   error
	signCount atomic.Int64
	keyCount  atomic.Int64
}

func (self *testReadSigner) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	self.keyCount.Add(1)
	if provider != computeservice.ComputeProviderIdEngy {
		return nil, computeservice.GammaSignerUnknownProvider
	}
	return &computeservice.ComputeHotkey{Ss58: self.ss58, PublicKey: self.publicKey[:], Scheme: computeservice.ComputeBtauthSchemeSr25519}, nil
}

func (self *testReadSigner) SignAccountRead(_ context.Context, _ computeservice.ComputeProviderId, message []byte) ([]byte, error) {
	self.signCount.Add(1)
	if self.refusal != nil {
		return nil, self.refusal
	}
	return append([]byte("signed "), message...), nil
}

func testBearer(fill byte) (bearer string, digest string) {
	bearer = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
	return bearer, fmt.Sprintf("%x", sha256.Sum256([]byte(bearer)))
}

// Only taskworker's bearer reaches the signer, and each refusal is a status alone.
func TestSigningRouteTakesTaskworkerAlone(t *testing.T) {
	bearer, digest := testBearer(1)
	apiBearer, apiDigest := testBearer(2)
	verifier, err := server.NewInternalGateVerifier(fmt.Appendf(nil, "taskworker: {class: taskworker, sha256: [%s]}\nconnect: {class: connect, sha256: [%s]}\n", digest, apiDigest))
	if err != nil {
		t.Fatal(err)
	}
	signer := &testReadSigner{publicKey: computeservice.GammaAccountId{9}, ss58: computeservice.GammaAccountId{9}.Ss58()}
	handler, err := NewHandler(signer, verifier, nil)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(method string, bearer string, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "http://compute.example"+Path, strings.NewReader(body))
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	whole := `{"provider":"engy","message":"bG9va3Vw"}`
	for name, refused := range map[string]struct {
		method, bearer, body string
		status               int
	}{
		"no bearer":          {method: http.MethodPost, body: whole, status: http.StatusForbidden},
		"another service":    {method: http.MethodPost, bearer: apiBearer, body: whole, status: http.StatusForbidden},
		"an unknown bearer":  {method: http.MethodPost, bearer: "a sidecar's token", body: whole, status: http.StatusForbidden},
		"a GET":              {method: http.MethodGet, bearer: bearer, body: whole, status: http.StatusMethodNotAllowed},
		"no JSON":            {method: http.MethodPost, bearer: bearer, body: "engy", status: http.StatusBadRequest},
		"another field":      {method: http.MethodPost, bearer: bearer, body: `{"provider":"engy","spend":1}`, status: http.StatusBadRequest},
		"past its size":      {method: http.MethodPost, bearer: bearer, body: `{"provider":"` + strings.Repeat("x", 5000) + `"}`, status: http.StatusBadRequest},
		"a provider with no": {method: http.MethodPost, bearer: bearer, body: `{"provider":"saygm","message":"bG9va3Vw"}`, status: http.StatusNotFound},
	} {
		if recorder := ask(refused.method, refused.bearer, refused.body); recorder.Code != refused.status || strings.Contains(recorder.Body.String(), bearer) {
			t.Fatalf("%s: %d %s", name, recorder.Code, recorder.Body.String())
		}
	}
	if signer.signCount.Load() != 0 {
		t.Fatal("a refused request reached the signer")
	}
	if recorder := ask(http.MethodPost, bearer, whole); recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("taskworker's lookup: %d", recorder.Code)
	}
	signer.refusal = computeservice.GammaSignerRateLimited
	if recorder := ask(http.MethodPost, bearer, whole); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("past the signer's rate: %d", recorder.Code)
	}
	signer.refusal = computeservice.GammaSignerPolicyRefused
	if recorder := ask(http.MethodPost, bearer, whole); recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a message the signer does not sign: %d", recorder.Code)
	}
}

// The client signs as the broker's signer does, keeps K_P for its time, and takes no answer that is not whole. No error
// of its holds the bearer.
func TestSigningClientAsksTheBlock(t *testing.T) {
	bearer, digest := testBearer(1)
	verifier, err := server.NewInternalGateVerifier(fmt.Appendf(nil, "taskworker: {class: taskworker, sha256: [%s]}\n", digest))
	if err != nil {
		t.Fatal(err)
	}
	signer := &testReadSigner{publicKey: computeservice.GammaAccountId{9}, ss58: computeservice.GammaAccountId{9}.Ss58()}
	handler, err := NewHandler(signer, verifier, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(Path, handler)
	listener := httptest.NewServer(mux)
	defer listener.Close()
	redirect := httptest.NewServer(http.RedirectHandler(listener.URL+Path, http.StatusTemporaryRedirect))
	defer redirect.Close()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	settings := DefaultSettings()
	client, err := NewClient(&ClientArgs{ComputeUrl: listener.URL, Bearer: bearer, Settings: settings, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	engy := computeservice.ComputeProviderIdEngy
	for range 3 {
		if hotkey, err := client.Hotkey(engy); err != nil || hotkey.Ss58 != signer.ss58 || !bytes.Equal(hotkey.PublicKey, signer.publicKey[:]) {
			t.Fatalf("K_P: %+v, %v", hotkey, err)
		}
	}
	if signer.keyCount.Load() != 1 {
		t.Fatalf("K_P was asked %d times within its time, want once", signer.keyCount.Load())
	}
	clock.Advance(settings.HotkeyTimeout)
	if _, err := client.Hotkey(engy); err != nil || signer.keyCount.Load() != 2 {
		t.Fatalf("K_P past its time was asked %d times in all: %v", signer.keyCount.Load(), err)
	}
	if signature, err := client.SignBtauth(t.Context(), engy, []byte("lookup"), nil); err != nil || string(signature) != "signed lookup" {
		t.Fatalf("the signature: %q, %v", signature, err)
	}
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), bearer) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, err = client.SignBtauth(t.Context(), engy, nil, nil)
	refused("no message", err)
	spend := computeservice.ComputeHotkeySpend{RequestId: sidecar.NewId(), NanoUsd: 1}
	signed := signer.signCount.Load()
	_, err = client.SignBtauth(t.Context(), engy, []byte("lookup"), &spend)
	refused("a call with its cost", err)
	refused("the permit of a call", client.Permit(t.Context(), engy, spend))
	if signer.signCount.Load() != signed {
		t.Fatal("a call with its cost reached the block")
	}
	_, err = client.Hotkey(computeservice.ComputeProviderIdSaygm)
	refused("a provider with no K_P", err)
	signer.refusal = computeservice.GammaSignerPolicyRefused
	_, err = client.SignBtauth(t.Context(), engy, []byte("a call"), nil)
	refused("a refused message", err)
	signer.refusal, signer.ss58 = nil, computeservice.GammaAccountId{10}.Ss58()
	_, err = client.SignBtauth(t.Context(), engy, []byte("lookup"), nil)
	refused("an answer whose hotkey is not its public key's", err)
	signCount := signer.signCount.Load()
	redirected, err := NewClient(&ClientArgs{ComputeUrl: redirect.URL, Bearer: bearer, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	_, err = redirected.SignBtauth(t.Context(), engy, []byte("lookup"), nil)
	refused("a redirect", err)
	if signer.signCount.Load() != signCount {
		t.Fatal("the bearer followed a redirect")
	}
	for name, args := range map[string]*ClientArgs{
		"no args": nil, "no bearer": {ComputeUrl: listener.URL}, "no url": {Bearer: bearer},
		"a final slash": {ComputeUrl: listener.URL + "/", Bearer: bearer}, "another scheme": {ComputeUrl: "ftp://compute.example", Bearer: bearer},
	} {
		_, err := NewClient(args)
		refused(name, err)
	}
}
