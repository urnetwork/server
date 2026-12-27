package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// §7.6's domain routes (TEAM-M6-06), each the network credential's and the
// network owner's by the role gate (route_authz.go, route_permission.go). Each
// answers 503 until the binary links MG6. All plans verify the same TXT challenge.

// GET /network/domains: the network's own domains, verified or waiting, each with
// its TXT record. An unexpected failure answers 503 with a fixed message, its
// cause kept in the server log.
func GetNetworkDomains(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(model.GetNetworkDomains), w, r)
}

// POST /network/domain-add: adds a domain to verify and answers its TXT
// record.
func AddNetworkDomain(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.AddNetworkDomain, w, r)
}

// POST /network/domain-verify: looks the domain's TXT record up.
func VerifyNetworkDomain(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.VerifyNetworkDomain, w, r)
}

// POST /network/domain-remove: removes a domain, verified or not.
func RemoveNetworkDomain(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RemoveNetworkDomain, w, r)
}

// POST /auth/sso-discover (§7.6, TEAM-M6-06): Public. It reads no credential.
func NetworkSsoDiscover(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.NetworkSsoDiscover, w, r)
}
