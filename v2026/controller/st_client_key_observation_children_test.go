// The observation routes refuse a child client's key history to every client
// but the child itself, as GET /key/<client_id>/history refuses it: a v1
// registration names the child's network. Each test runs the real client
// authentication wrapper, controller, SQL history and chain fixture, read by
// the validator's real HTTP reader with the caller's client token.
package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/validator"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// Another network with a top-level device and a window client of it, both
// with a registered key. Synthetic ids and names only.
type stClientKeyObservationOtherNetwork struct {
	networkId server.Id
	userId    server.Id
	parent    server.Id
	child     server.Id
	childJwt  *session.ByJwt
}

func newStClientKeyObservationOtherNetwork(tb testing.TB) *stClientKeyObservationOtherNetwork {
	tb.Helper()
	ctx := tb.Context()
	other := &stClientKeyObservationOtherNetwork{networkId: server.NewId(), userId: server.NewId(), parent: server.NewId(), child: server.NewId()}
	model.Testing_CreateNetwork(ctx, other.networkId, "key-observation-other-"+other.networkId.String(), other.userId)
	parentDevice, childDevice := server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, other.networkId, parentDevice, other.parent, "device", "test")
	model.Testing_CreateDevice(ctx, other.networkId, childDevice, other.child, "window", "test")
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, other.child, other.parent))
	})
	for index, clientId := range []server.Id{other.parent, other.child} {
		if err := SetClientKey(ctx, clientId, &connectprotocol.ClientKey{PublicKey: bytes.Repeat([]byte{byte(21 + index)}, 32)}); err != nil {
			tb.Fatal(err)
		}
	}
	other.childJwt = session.NewByJwt(other.networkId, other.userId, "key-observation-other", false, false).Client(childDevice, other.child)
	return other
}

// The singleton route through the real client wrapper.
func stClientKeyObservationTestEndpoint(tb testing.TB) *httptest.Server {
	tb.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.WrapWithInputRequireClient(SnClientKeyObservation, w, r)
	}))
	tb.Cleanup(endpoint.Close)
	return endpoint
}

func stClientKeyObservationTestRequest(clientId server.Id, boundary protocol.ClientKeyEffectiveBoundary, nonce byte) protocol.ClientKeyObservationRequest {
	return protocol.ClientKeyObservationRequest{ClientID: [16]byte(clientId), ValidatorHotkey: [32]byte{6}, NativeBlock: 101, NativeHash: [32]byte{7}, NativeEpoch: 2, DecisionBoundary: boundary, Nonce: [32]byte{nonce}}
}

// A client token of one network cannot observe another network's window
// client, whose registration names that network; the same caller still
// observes the other network's top-level device.
func TestStClientKeyObservationRefusesAnotherClientsChild(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, credential, _ := newStClientKeyHistoryControllerFixture(tb)
		other := newStClientKeyObservationOtherNetwork(tb)
		reader, err := validator.NewHTTPClientKeyHistoryReader(stClientKeyObservationTestEndpoint(tb).URL, func() string { return credential.Testing_Sign() })
		if err != nil {
			tb.Fatal(err)
		}

		encoded, err := reader.Read(tb.Context(), stClientKeyObservationTestRequest(other.parent, fixture.boundary, 1), protocol.MaxClientKeyHistoryResponseBytes)
		if err != nil {
			tb.Fatalf("another network's top-level device was not observed: %v", err)
		}
		if response, err := protocol.DecodeClientKeyHistoryResponse(encoded, protocol.MaxClientKeyHistoryResponseBytes); err != nil || len(response.History) != 1 {
			tb.Fatalf("top-level history differs: %v", err)
		}

		before := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter)
		if encoded, err := reader.Read(tb.Context(), stClientKeyObservationTestRequest(other.child, fixture.boundary, 2), protocol.MaxClientKeyHistoryResponseBytes); err == nil {
			response, _ := protocol.DecodeClientKeyHistoryResponse(encoded, protocol.MaxClientKeyHistoryResponseBytes)
			tb.Fatalf("another network's child client history was served to a foreign client token (%d records)", len(response.History))
		}
		if refused := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter); refused != before+1 {
			tb.Fatalf("the child refusal was counted %v times", refused-before)
		}
		// the answer is the 404 GET gives, not an unavailable 503
		clientSession := session.Testing_CreateClientSession(tb.Context(), credential)
		defer clientSession.Cancel()
		request, err := json.Marshal(stClientKeyObservationTestRequest(other.child, fixture.boundary, 3))
		if err != nil {
			tb.Fatal(err)
		}
		if result, err := SnClientKeyObservation(&SnClientKeyObservationArgs{ClientID: other.child, Request: request}, clientSession); err == nil || result != nil || err.Error() != "404 client key history is not published for this client" {
			tb.Fatalf("the child refusal is not a 404: %v", err)
		}
	})
}

// One batch member naming another network's window client refuses the whole
// batch; the same batch without it is observed.
func TestStClientKeyObservationsRefuseAnotherClientsChild(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, credential, _ := newStClientKeyHistoryControllerFixture(tb)
		other := newStClientKeyObservationOtherNetwork(tb)
		reader, err := validator.NewHTTPClientKeyHistoryReader(stClientKeyBatchTestEndpoint(tb).URL, func() string { return credential.Testing_Sign() })
		if err != nil {
			tb.Fatal(err)
		}
		batch := func(clientIds ...server.Id) []protocol.ClientKeyObservationRequest {
			requests := make([]protocol.ClientKeyObservationRequest, len(clientIds))
			for index, clientId := range clientIds {
				requests[index] = stClientKeyObservationTestRequest(clientId, fixture.boundary, byte(10+index))
			}
			sort.Slice(requests, func(i, j int) bool { return bytes.Compare(requests[i].ClientID[:], requests[j].ClientID[:]) < 0 })
			return requests
		}

		if err := SetClientKey(tb.Context(), *credential.ClientId, &connectprotocol.ClientKey{PublicKey: bytes.Repeat([]byte{9}, 32)}); err != nil {
			tb.Fatal(err)
		}
		responses, err := reader.ReadBatch(tb.Context(), batch(other.parent, *credential.ClientId), protocol.MaxClientKeyObservationBatchResponseBytes)
		if err != nil || len(responses) != 2 {
			tb.Fatalf("a batch of top-level clients was not observed: %v", err)
		}

		before := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter)
		if responses, err := reader.ReadBatch(tb.Context(), batch(other.parent, other.child), protocol.MaxClientKeyObservationBatchResponseBytes); err == nil {
			tb.Fatalf("a batch naming another network's child client was served (%d responses)", len(responses))
		}
		if refused := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter); refused != before+1 {
			tb.Fatalf("the child refusal was counted %v times", refused-before)
		}
	})
}

// A window client may observe its own history: it names only its own network.
func TestStClientKeyObservationServesAChildItself(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, _, _ := newStClientKeyHistoryControllerFixture(tb)
		other := newStClientKeyObservationOtherNetwork(tb)
		reader, err := validator.NewHTTPClientKeyHistoryReader(stClientKeyObservationTestEndpoint(tb).URL, func() string { return other.childJwt.Testing_Sign() })
		if err != nil {
			tb.Fatal(err)
		}
		encoded, err := reader.Read(tb.Context(), stClientKeyObservationTestRequest(other.child, fixture.boundary, 4), protocol.MaxClientKeyHistoryResponseBytes)
		if err != nil {
			tb.Fatalf("a child client could not observe itself: %v", err)
		}
		if response, err := protocol.DecodeClientKeyHistoryResponse(encoded, protocol.MaxClientKeyHistoryResponseBytes); err != nil || len(response.History) != 1 {
			tb.Fatalf("the child's own history differs: %v", err)
		}
	})
}
