// A client-key registration publishes nothing; a validator's observation of
// the client publishes its history before it answers (StRegisterClientKey,
// owner 2026-12-08). Through the actual controller, SQL history, the real sn
// validator HTTP reader and a local blob store. Every key and identity is
// synthetic.
package controller

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/validator"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/startifact"
)

// A registration commits its signed generation and stores no object, so its
// evidence hash is not found through the readers' path (GET /sn/evidence
// answers 404), until the real validator HTTP reader observes the client.
// That observation answers with the exact committed wrapper, and from then
// the readers' path serves it. An unchanged key's next registration stores
// nothing either.
func TestStClientKeyRegistrationIsPublishedOnlyOnceObserved(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, credential, _ := newStClientKeyHistoryControllerFixture(tb)
		key := bytes.Repeat([]byte{9}, 32)
		store, ok := server.LoadBlobStore()
		if !ok {
			tb.Fatal("the local blob store is not configured")
		}
		for range 2 {
			if err := SetClientKey(tb.Context(), *credential.ClientId, &connectprotocol.ClientKey{PublicKey: key}); err != nil {
				tb.Fatal(err)
			}
			objects, err := store.List(tb.Context(), store.Prefix())
			if err != nil || len(objects) != 0 {
				tb.Fatal("the registration published objects before any observation", len(objects), err)
			}
		}
		history, err := model.LoadStClientKeyHistory(tb.Context(), fixture.domain, *credential.ClientId, model.MaxStClientKeyHistoryRegistrations, model.MaxStClientKeyHistoryBytes)
		if err != nil || len(history) != 1 {
			tb.Fatal("the registration's generation is not committed once", len(history), err)
		}
		if _, err := startifact.OpenEvidenceContent(tb.Context(), store, history[0].EvidenceHash); !server.IsBlobNotFound(err) {
			tb.Fatal("the unobserved registration's hash is found", err)
		}

		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			router.WrapWithInputRequireClient(SnClientKeyObservation, w, r)
		}))
		defer endpoint.Close()
		reader, err := validator.NewHTTPClientKeyHistoryReader(endpoint.URL, func() string { return credential.Testing_Sign() })
		if err != nil {
			tb.Fatal(err)
		}
		request := protocol.ClientKeyObservationRequest{ClientID: [16]byte(*credential.ClientId), ValidatorHotkey: [32]byte{6}, NativeBlock: 101, NativeHash: [32]byte{7}, NativeEpoch: 2, DecisionBoundary: fixture.boundary, Nonce: [32]byte{8}}
		encoded, err := reader.Read(tb.Context(), request, protocol.MaxClientKeyHistoryResponseBytes)
		if err != nil {
			tb.Fatal(err)
		}
		response, err := protocol.DecodeClientKeyHistoryResponse(encoded, protocol.MaxClientKeyHistoryResponseBytes)
		if err != nil || len(response.History) != 1 || !bytes.Equal(response.History[0], history[0].EvidenceBytes) {
			tb.Fatal("the observation did not answer the committed wrapper", err)
		}
		content, err := startifact.OpenEvidenceContent(tb.Context(), store, history[0].EvidenceHash)
		if err != nil {
			tb.Fatal("the observed registration is not published", err)
		}
		data, err := io.ReadAll(io.LimitReader(content, startifact.MaxClientKeyEvidenceBytes+1))
		if closeErr := content.Close(); err == nil {
			err = closeErr
		}
		if err != nil || !bytes.Equal(data, history[0].EvidenceBytes) {
			tb.Fatal("the published registration differs from its committed wrapper", err)
		}
	})
}
