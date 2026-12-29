package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// ProviderClientVerdictSubmit receives one client-reported blackhole verdict.
//
// Unlike the other provider-probing ingest endpoints in this package, this one
// is NOT operator-secret authed: the reporter is a real client network.
// WrapWithInputRequireAuth fails closed with a 401 when the jwt is missing or
// unparseable.
//
// All validation lives in model.SubmitProviderClientVerdict, which stores
// nothing until the apps report; the strict (unknown-field-rejecting) decode is
// attached to the args type, because the router's decoder is shared by every
// endpoint and must not be tightened globally.
func ProviderClientVerdictSubmit(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.SubmitProviderClientVerdict, w, r)
}
