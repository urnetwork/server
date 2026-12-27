package handlers

import (
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The network's name (controller/network_name_controller.go; sidecar DESIGN-NAMES.md). /network/name and its acts are the
// network credential's; /names/* are for everybody, with the caller's network known where a credential is sent.

// GET /network/name: the name as its network sees it, with what waits for the person.
func GetNetworkName(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetNetworkName, w, r)
}

// POST /network/name/x-start: begins the proof of an X account.
func StartNetworkNameX(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(func(args *controller.NetworkNameXStartArgs, clientSession *session.ClientSession) (*controller.NetworkNameXStartResult, error) {
		return controller.StartNetworkNameX(args, clientSession, r)
	}, w, r)
}

// POST /network/name/x-finish: ends it, and answers which name the account can have here.
func FinishNetworkNameX(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.FinishNetworkNameX, w, r)
}

// POST /network/name/claim: takes or claims the name that was offered.
func ClaimNetworkNameWithX(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ClaimNetworkNameWithX, w, r)
}

// POST /network/name/claim-cancel: the claimant takes the claim back.
func CancelNetworkNameClaim(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.CancelNetworkNameClaim, w, r)
}

// POST /network/name/hand-over: the network that has the name picks another one and lets it go now.
func HandOverNetworkName(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.HandOverNetworkName, w, r)
}

// POST /network/name/object: it objects, and a person decides.
func ObjectNetworkNameClaim(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ObjectNetworkNameClaim, w, r)
}

// POST /network/name/show-handle: whether others see the X account beside the name.
func ShowNetworkNameHandle(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ShowNetworkNameHandle, w, r)
}

// POST /names/claim: a claim by a right to the name.
func FileNetworkNameRights(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.FileNetworkNameRights, w, r)
}

// POST /names/report: "Report this name".
func ReportNetworkName(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.ReportNetworkName, w, r)
}

// POST /names/case: a case, for its sides.
func GetNetworkNameCase(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.GetNetworkNameCase, w, r)
}

// POST /names/case-act: an answer, more time, a withdrawal, an appeal, or taking the name.
func ActInNetworkNameCase(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.ActInNetworkNameCase, w, r)
}

// GET /names/addresses-moved?after=<name>: the addresses that came to another network, for programs that fill logins. The
// answer is the same for everybody, so any cache may keep it as long as the server itself does.
func GetMovedNetworkNameAddresses(w http.ResponseWriter, r *http.Request) {
	router.WrapNoAuth(func(clientSession *session.ClientSession) (*controller.NetworkNameMovedAddressesResult, error) {
		return controller.GetMovedNetworkNameAddresses(r.URL.Query().Get("after"), clientSession)
	}, w, r, func(clientSession *session.ClientSession, result *controller.NetworkNameMovedAddressesResult) bool {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(controller.NetworkNameMovedAddressesAge/time.Second)))
		return false
	})
}
