// Genuine authenticated Connect dispatch drives the actual Rpc and Sql path,
// with the real client-side processed retry owner.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
)

// Carries the actual serialized controller result, paused before the client
// can receive it. A success cannot be inferred from the pending Sql row.
type stClientKeyRegistrationProcessedReply struct {
	result  ConnectControlResult
	err     error
	respond chan struct{}
}

// A real authority failure leaves no durable row, so the key cannot become
// ready; the client's processed retry acquires fresh authority and
// registers. A registration publishes nothing, so the store stays empty
// (StRegisterClientKey).
func testStClientKeyRegistrationReadinessRetry(t testing.TB) {
	t.Helper()
	fixture, credential, cfg, _ := newStClientKeyRegistrationFixture(t, 1, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	fixture.stateLock.Lock()
	fixture.base.fault = "root"
	fixture.stateLock.Unlock()
	replies := make(chan stClientKeyRegistrationProcessedReply, 2)
	var requests atomic.Int64
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/connect/control" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		actual := httptest.NewRecorder()
		router.WrapWithInputRequireClient(ConnectControl, actual, r)
		reply := stClientKeyRegistrationProcessedReply{respond: make(chan struct{}, 1)}
		reply.err = json.Unmarshal(actual.Body.Bytes(), &reply.result)
		if actual.Code != http.StatusOK {
			reply.err = errors.Join(reply.err, errors.New("authenticated control did not return its application result"))
		}
		select {
		case replies <- reply:
		case <-r.Context().Done():
			return
		}
		select {
		case <-reply.respond:
		case <-r.Context().Done():
			return
		}
		for key, values := range actual.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(actual.Code)
		_, _ = w.Write(actual.Body.Bytes())
	}))
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	control := connect.NewApiOutOfBandControl(ctx, strategy, credential.Testing_Sign(), endpoint.URL)
	settings := connect.DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = connect.EncryptionModeOff
	settings.Log = connect.NewNoopLogger()
	settings.ClientKeyRegistrationRequired = true
	seed := sha256.Sum256(credential.ClientId[:])
	settings.ClientKeySeed = seed[:]
	client := connect.NewClient(ctx, connect.Id(*credential.ClientId), control, settings)
	t.Cleanup(func() {
		cancel()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer joinCancel()
		if err := client.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		if err := control.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		strategy.Close()
		endpoint.Close()
	})
	awaitReply := func() stClientKeyRegistrationProcessedReply {
		select {
		case reply := <-replies:
			return reply
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return stClientKeyRegistrationProcessedReply{}
	}
	manager := client.ClientKeyManager()
	if manager == nil {
		t.Fatal("actual processed key manager is unavailable")
	}
	first := awaitReply()
	if first.err != nil || first.result.Error == nil || manager.Registered() {
		t.Fatal("real failed registration was acknowledged", first.err, first.result.Error)
	}
	stClientKeyRegistrationAssertNoRow(t, *credential.ClientId)
	fixture.stateLock.Lock()
	fixture.base.fault = ""
	fixture.stateLock.Unlock()
	first.respond <- struct{}{}
	second := awaitReply()
	if second.err != nil || second.result.Error != nil || manager.Registered() {
		t.Fatal("retry completed before actual response or remained failed", second.err, second.result.Error)
	}
	stClientKeyRegistrationAssertStored(t, fixture, cfg, credential, manager.PublicKey(), fixture.snapshot().boundary)
	second.respond <- struct{}{}
	if err := manager.WaitForRegistration(ctx); err != nil {
		t.Fatal(err)
	}
	if !manager.Registered() || requests.Load() != 2 {
		t.Fatal("the retried registration did not make the current key ready exactly once", requests.Load())
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		t.Fatal("actual publication store disappeared")
	}
	objects, err := store.List(ctx, store.Prefix())
	if err != nil || len(objects) != 0 {
		t.Fatal("a registration published objects before any observation", len(objects), err)
	}
	if requests, methods := fixture.counts(); requests != 9 || methods != 41 {
		t.Fatal("retry reused stale completed authority or bypassed original reads", requests, methods)
	}
}

// A genuine authority failure has no durable row and cannot become ready; a
// later request must acquire fresh authority before it registers.
func TestStClientKeyRegistrationReadinessRetriesAuthorityFailure(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) { testStClientKeyRegistrationReadinessRetry(tb) })
}
