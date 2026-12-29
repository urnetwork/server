package handlers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

// The attempt objects' records and proofs name providers and the outcome of
// each trial. Until validators run the reader that signs in, the reads stay
// open to everyone. Signed in, only the operator's monitor, with the operator
// secret, and an admitted validator, with its bearer and class token, read
// them: everyone else is answered 401, and a bearer that cannot be checked
// now 503. No answer may be cached (owner decision 51, 2026-12-12: "Sign-in,
// 30-day delete").
func TestSnAttemptArtifactReadsSignIn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer withStubOperatorIngestSecret("synthetic-operator-secret")()
		classKey := bytes.Repeat([]byte{0x5e}, 32)
		previousClass := verifyEvidenceValidatorClass
		verifyEvidenceValidatorClass = session.Testing_NewValidatorClassVerifier(classKey)
		defer func() { verifyEvidenceValidatorClass = previousClass }()
		previousSignIn := snAttemptArtifactReadsSignIn
		defer func() { snAttemptArtifactReadsSignIn = previousSignIn }()

		// an admitted validator's client and bearer
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "attempt-readers-"+networkId.String(), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "validator", "attempt-readers")
		bearer := session.NewByJwt(networkId, userId, "attempt-readers", false, false).Client(deviceId, clientId).Testing_Sign()
		now := server.NowUtc()
		classToken := func(clientId server.Id) string {
			token, err := session.Testing_SignValidatorClass(classKey, session.ValidatorClassClaims{
				ClientId: clientId, NetworkId: networkId, Hotkey: "aa", Activation: "bb",
				IssuedAt: now.Unix(), ExpiresAt: now.Add(4 * time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}

		type reader struct {
			name    string
			label   string
			headers map[string]string
		}
		nobody := reader{name: "nobody", label: snAttemptArtifactReaderNone}
		refused := []reader{
			nobody,
			{name: "a wrong operator secret", label: snAttemptArtifactReaderNone, headers: map[string]string{"X-UR-Operator-Secret": "synthetic-guess"}},
			{name: "a bearer without a class token", label: snAttemptArtifactReaderNone, headers: map[string]string{"Authorization": "Bearer " + bearer}},
			{name: "a class token of another client", label: snAttemptArtifactReaderNone, headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(server.NewId())}},
			{name: "a class token without its bearer", label: snAttemptArtifactReaderNone, headers: map[string]string{"X-UR-Validator-Class": classToken(clientId)}},
		}
		monitor := reader{name: "the monitor", label: snAttemptArtifactReaderOperator, headers: map[string]string{"X-UR-Operator-Secret": "synthetic-operator-secret"}}
		validator := reader{name: "an admitted validator", label: snAttemptArtifactReaderValidator, headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(clientId)}}

		data := []byte("{\"sequence\":1}\n")
		target := "https://operator.example/sn/attempt-artifact?kind=metadata&hash=" + snAttemptTestHash(data)
		request := func(ctx context.Context, method string, current reader) *http.Request {
			req := httptest.NewRequestWithContext(ctx, method, target, nil)
			req.RemoteAddr = "192.0.2.62:4500"
			for key, value := range current.headers {
				req.Header.Set(key, value)
			}
			return req
		}
		counted := func(method, label, answer string) float64 {
			return testutil.ToFloat64(snAttemptArtifactReads.WithLabelValues(method, label, answer))
		}
		admit := func(ctx context.Context, method string, signIn bool, current reader, want bool, answer string) *httptest.ResponseRecorder {
			t.Helper()
			label := snAttemptArtifactReadGet
			if method == http.MethodHead {
				label = snAttemptArtifactReadHead
			}
			readerLabel := current.label
			if ctx.Err() != nil {
				readerLabel = snAttemptArtifactReaderUnchecked
			}
			before := counted(label, readerLabel, answer)
			w := httptest.NewRecorder()
			if got := admitSnAttemptArtifactReader(label, signIn, w, request(ctx, method, current)); got != want {
				t.Fatalf("%s %s (sign-in %t): admitted %t, want %t; status %d", current.name, method, signIn, got, want, w.Code)
			}
			if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "private, no-store" {
				t.Fatalf("%s %s: Cache-Control %q", current.name, method, cacheControl)
			}
			if got := counted(label, readerLabel, answer) - before; got != 1 {
				t.Fatalf("%s %s was counted %v times as %s %s", current.name, method, got, readerLabel, answer)
			}
			return w
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()

		for _, method := range []string{http.MethodGet, http.MethodHead} {
			// open: everyone is served, and counted by reader
			for _, current := range []reader{nobody, monitor, validator} {
				admit(ctx, method, false, current, true, snAttemptArtifactAnswerServed)
			}
			// a validator's bearer that cannot be checked is still served while open
			admit(canceled, method, false, validator, true, snAttemptArtifactAnswerServed)

			// signed in: the monitor and an admitted validator only
			for _, current := range refused {
				if w := admit(ctx, method, true, current, false, snAttemptArtifactAnswerRefused); w.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s signed in: status %d, want 401", current.name, method, w.Code)
				}
			}
			for _, current := range []reader{monitor, validator} {
				admit(ctx, method, true, current, true, snAttemptArtifactAnswerServed)
			}
			if w := admit(canceled, method, true, validator, false, snAttemptArtifactAnswerRefused); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("an unchecked validator %s signed in: status %d, want 503", method, w.Code)
			}
		}

		// the route's handlers ask the switch before the store
		snAttemptArtifactReadsSignIn = func() bool { return true }
		get := httptest.NewRecorder()
		SnAttemptArtifact(get, request(ctx, http.MethodGet, nobody))
		head := httptest.NewRecorder()
		SnAttemptArtifactHead(head, request(ctx, http.MethodHead, nobody))
		for _, w := range []*httptest.ResponseRecorder{get, head} {
			if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("ETag") != "" {
				t.Fatalf("an anonymous read through the route: status %d, header %v", w.Code, w.Header())
			}
		}
	})
}

// A served object, its head included, may not be kept by a cache.
func TestSnAttemptArtifactAnswersAreNotCached(t *testing.T) {
	t.Parallel()
	store := server.NewLocalBlobStore(t.TempDir(), "attempt-api")
	data := []byte("{\"sequence\":1}\n")
	hash := snAttemptTestHash(data)
	if err := startifact.PublishAttemptObject(t.Context(), store, snAttemptTestBounds(), "records", hash, data); err != nil {
		t.Fatal(err)
	}
	target := "https://operator.example/sn/attempt-artifact?kind=records&hash=" + hash
	get := httptest.NewRecorder()
	serveSnAttemptArtifact(get, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil), func() (server.BlobStore, bool) { return store, true }, snAttemptTestBounds(), make(chan struct{}, 1))
	head := httptest.NewRecorder()
	serveSnAttemptArtifactHead(head, httptest.NewRequestWithContext(t.Context(), http.MethodHead, target, nil), func() (server.BlobStore, bool) { return store, true }, snAttemptTestBounds(), make(chan struct{}, 1))
	for name, w := range map[string]*httptest.ResponseRecorder{"get": get, "head": head} {
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "private, no-store, no-transform" || w.Header().Get("ETag") != `"`+hash+`"` {
			t.Fatalf("%s: status %d, header %v", name, w.Code, w.Header())
		}
	}
	if !bytes.Equal(get.Body.Bytes(), data) {
		t.Fatalf("get body %q", get.Body.Bytes())
	}
}

// An object that is not stored, never stored or deleted after its
// retention, answers 404 to the GET as to the head, which nothing may
// cache, not the 502 of a storage failure that a reader retries (owner
// decision 55, 2026-12-12).
func TestSnAttemptArtifactMissingObjectIsNotFound(t *testing.T) {
	t.Parallel()
	store := server.NewLocalBlobStore(t.TempDir(), "attempt-api")
	target := "https://operator.example/sn/attempt-artifact?kind=proofs&hash=" + snAttemptTestHash([]byte("{\"sequence\":9}\n"))
	get := httptest.NewRecorder()
	serveSnAttemptArtifact(get, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil), func() (server.BlobStore, bool) { return store, true }, snAttemptTestBounds(), make(chan struct{}, 1))
	head := httptest.NewRecorder()
	serveSnAttemptArtifactHead(head, httptest.NewRequestWithContext(t.Context(), http.MethodHead, target, nil), func() (server.BlobStore, bool) { return store, true }, snAttemptTestBounds(), make(chan struct{}, 1))
	for name, w := range map[string]*httptest.ResponseRecorder{"get": get, "head": head} {
		if w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" {
			t.Fatalf("%s of a missing object: status %d, header %v", name, w.Code, w.Header())
		}
	}
}
