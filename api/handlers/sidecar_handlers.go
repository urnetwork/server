package handlers

import (
	"net/http"
	"strconv"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// §5.15's sidecar identity routes, Client class on the strict_exp allowlist
// (api/route_authz.go).

// POST /sidecar/bind: a client token only, the client the binding names.
func SidecarBind(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(controller.SidecarBind, w, r)
}

// POST /sidecar/let-in: a client token only, the device that says who is let in.
func SidecarLetIn(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(controller.SidecarLetIn, w, r)
}

// POST /sidecar/storage-holder: a client token only, an Owner's device that says which device has the network's own storage.
func SidecarStorageHolder(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(controller.SidecarStorageHolder, w, r)
}

// GET /sidecar/identity/<sidecar_id>[?before_generation=<g>].
func GetSidecarIdentity(w http.ResponseWriter, r *http.Request) {
	pathValues := router.GetPathValues(r)
	sidecarId, err := server.ParseId(pathValues[0])
	if err != nil {
		http.Error(w, "Invalid sidecar id.", http.StatusBadRequest)
		return
	}
	query := r.URL.Query()
	lookup := &controller.GetSidecarIdentityArgs{SidecarId: &sidecarId}
	if modes, requested := query["browser_admission"]; requested {
		mode := ""
		if len(modes) == 1 {
			mode = modes[0]
		}
		lookup.BrowserAdmission = &mode
	}
	if before := query.Get("before_generation"); before != "" {
		beforeGeneration, err := strconv.ParseInt(before, 10, 64)
		if err != nil || beforeGeneration < 1 {
			http.Error(w, "Invalid generation.", http.StatusBadRequest)
			return
		}
		lookup.BeforeGeneration = beforeGeneration
	}
	impl := func(clientSession *session.ClientSession) (*controller.GetSidecarIdentityResult, error) {
		return controller.GetSidecarIdentity(lookup, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}

// GET /sidecar/identity?client_id=<id> (plan-CORE-client-to-sidecar-lookup).
func GetSidecarIdentityByClient(w http.ResponseWriter, r *http.Request) {
	clientId, err := server.ParseId(r.URL.Query().Get("client_id"))
	if err != nil {
		http.Error(w, "Invalid client id.", http.StatusBadRequest)
		return
	}
	lookup := &controller.GetSidecarIdentityArgs{ClientId: &clientId}
	impl := func(clientSession *session.ClientSession) (*controller.GetSidecarIdentityResult, error) {
		return controller.GetSidecarIdentity(lookup, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}

// GET /sidecar/signing-key/<hex hash> (§5.15; owner decision 821): a found key carries a year's Cache-Control,
// a refusal none.
func GetSidecarSigningKey(w http.ResponseWriter, r *http.Request) {
	hash, ok := controller.ParseSidecarSigningKeyHash(router.GetPathValues(r)[0])
	if !ok {
		http.Error(w, "Invalid signing key hash.", http.StatusBadRequest)
		return
	}
	impl := func(clientSession *session.ClientSession) (*controller.GetSidecarSigningKeyResult, error) {
		result, err := controller.GetSidecarSigningKey(hash, clientSession)
		if err == nil {
			w.Header().Set("Cache-Control", controller.SidecarSigningKeyCacheControl)
		}
		return result, err
	}
	router.WrapRequireAuth(impl, w, r)
}
