package handlers

import (
	"net/http"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// GET /sidecar/limits (DESIGN.md 20.7, 20.14): the caller's network's QuotaLimits, its
// tier and every limit after its network_sidecar_limit rows, for local pre-checks.
// Client class on §7.4's strict_exp allowlist (api/route_authz.go). Reads no Postgres
// once the tier and the row snapshot are warm (R-QUOTA-5), but for where the network is
// billed, one row by its key, and for a network whose log is with us: whether a device
// moved it here, and if so whether its files are taken. With them how many devices the
// network may have connected and has (NetworkDeviceLimits), one Redis read, and when its
// first days with their lower limits end (NetworkFirstDaysLimits), one row by its key.
// After a plan's end, what becomes of the network's files (NetworkPlanEndLimits), read by
// its key too, so that a payment, a move home and the deletion show at the next request.
// Whether its storage can go home (NetworkStorageHomeLimits), as fresh.
func GetSidecarLimits(w http.ResponseWriter, r *http.Request) {
	impl := func(clientSession *session.ClientSession) (*sidecar.QuotaLimits, error) {
		networkId := clientSession.ByJwt.NetworkId
		limits := model.NetworkStorageLimits(clientSession.Ctx, networkId, model.NetworkQuotaLimits(clientSession.Ctx, networkId))
		limits = model.NetworkDeviceLimits(clientSession.Ctx, networkId, model.NetworkBilledLimits(clientSession.Ctx, networkId, limits))
		limits = model.NetworkFirstDaysLimits(clientSession.Ctx, networkId, limits)
		limits = model.NetworkPlanEndLimits(clientSession.Ctx, networkId, limits)
		limits = model.NetworkStorageHomeLimits(clientSession.Ctx, networkId, limits)
		return model.NetworkLogMoveLimits(limits), nil
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}
