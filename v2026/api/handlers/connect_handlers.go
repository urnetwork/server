package handlers

import (
	"net/http"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A request whose every frame is a PeerAudit is answered empty from its body,
// before its credential is read (controller/connect_control_discard.go); the
// route's intended network and lag.dev guest gates still run first. A request
// over its verified client's limit is answered 429 with Retry-After before
// the client state query (controller/connect_control_limit.go). A request
// whose every frame repeats a route already refused for the credential's own
// client is answered from that refusal, also before the query
// (controller/connect_control_refusal_replay.go), a route refused for its
// payer's balance only when a proof of the payer's grants made then refuses it
// again (controller/connect_control_balance_refusal.go); every other request
// authenticates as before.
func ConnectControl(w http.ResponseWriter, r *http.Request) {
	r, finish := router.ObserveConnectControl(r)
	defer finish()
	router.WrapWithInputRequireClientUnlessAnswered(
		// answers a pack of one audit before authentication; nil turns the
		// discard off, and such a pack then authenticates, spends the client's
		// limit and is answered by the dispatch's no-op
		controller.DiscardConnectControl,
		controller.PrepareConnectControl,
		controller.ReplyConnectControl,
		controller.ConnectControl,
		w,
		r,
	)
}

// Bind the router-owned notifier and stuck provider reports, either of which
// may be nil, without creating a request-owned subscription service or
// replacing the HTTP request's cancellation and deadline.
func ConnectControlWithOwners(notifications *model.ContractOriginNotifications, stuckProviders *controller.StuckProviderSignals) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if notifications != nil {
			ctx = model.WithContractOriginNotifications(ctx, notifications)
		}
		if stuckProviders != nil {
			ctx = controller.WithStuckProviderSignals(ctx, stuckProviders)
		}
		ConnectControl(w, r.WithContext(ctx))
	}
}

// GetClientKey backs `GET /key/<client_id>`. Unauthenticated by design: the
// value is a public Ed25519 key meant to be fetchable by any peer that wants to
// bind a client_id to a signing key out-of-band of the contract pipeline.
func GetClientKey(w http.ResponseWriter, r *http.Request) {
	pathValues := router.GetPathValues(r)
	clientId, err := server.ParseId(pathValues[0])
	if err != nil {
		http.Error(w, "Invalid client id.", http.StatusBadRequest)
		return
	}
	args := &controller.GetClientKeyArgs{
		ClientId: clientId,
	}
	impl := func(clientSession *session.ClientSession) (*controller.GetClientKeyResult, error) {
		return controller.GetClientKey(args, clientSession)
	}
	router.WrapNoAuth(impl, w, r)
}

// GetClientKeyHistory backs `GET /key/<client_id>/history`. Unauthenticated for
// the same reason as GetClientKey: it returns already-published signed
// evidence. An operator that does not run the signed path returns an empty
// history with 200, so a client can tell "no signed evidence" from "could not
// reach the operator" without parsing status codes.
func GetClientKeyHistory(w http.ResponseWriter, r *http.Request) {
	pathValues := router.GetPathValues(r)
	clientId, err := server.ParseId(pathValues[0])
	if err != nil {
		http.Error(w, "Invalid client id.", http.StatusBadRequest)
		return
	}
	// a client with post quantum on asks for the attestation of the head
	// (connect PLATFORM-AUTH.md §11)
	postQuantum, held := connect.ParsePlatformSignatureRequest(r.URL.Query())
	args := &controller.GetClientKeyHistoryArgs{
		ClientId:                    clientId,
		PostQuantum:                 postQuantum,
		HeldCertificateHashPrefixes: held,
		// a client that reads registration v2 says so (registration=v2)
		RegistrationV2: r.URL.Query().Get(controller.ClientKeyHistoryRegistrationParameter) == controller.ClientKeyHistoryRegistrationV2,
	}
	impl := func(clientSession *session.ClientSession) (*controller.GetClientKeyHistoryResult, error) {
		return controller.GetClientKeyHistory(args, clientSession)
	}
	router.WrapNoAuth(impl, w, r)
}
