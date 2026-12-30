package handlers

import (
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// GET /sidecar/limits's body: QuotaLimits, whose fields every device reads, when its stored bytes were counted, and what
// only some devices may read.
type sidecarLimitsResult struct {
	*sidecar.QuotaLimits
	// When stored_byte_count was counted (QD-1240); left out where api keeps no count.
	StoredByteTime *time.Time `json:"stored_byte_time,omitempty"`
	// payment_failed in a lapse a failed payment began, to a device of the network's Owner or of a Billing admin
	// (model.NetworkGraceReasonForClient); left out for every other caller and reason.
	GraceReason string `json:"grace_reason,omitempty"`
	// The Team's paid seats, to a device of an Owner or an Admin that asks with team_seats before it signs a change of
	// roles (model.TeamSeatRoomForClient, §20.9); left out for every other caller, and for a Team held to no number.
	TeamSeats *model.TeamSeatRoom `json:"team_seats,omitempty"`
	// Once the database was restored, since when it lacks what was written, in unix milliseconds; left out otherwise.
	RestoredSinceMs int64 `json:"restored_since_ms,omitempty"`
	// The plan has storage here and the network's own devices still hold what it has, whose move they offer
	// (model.NetworkStorageOffered, DESIGN-UI.md ST13); left out otherwise.
	StorageOffered bool `json:"storage_offered,omitempty"`
}

// GET /sidecar/limits (DESIGN.md 20.7, 20.14): the caller's network's QuotaLimits, its
// tier and every limit after its network_sidecar_limit rows, for local pre-checks, and
// the reason for a grace where the caller's person may see the network's billing.
// Client class on §7.4's strict_exp allowlist (api/route_authz.go). Reads no Postgres
// once the tier and the row snapshot are warm (R-QUOTA-5), but for where the network is
// billed, one row by its key, for a network in a lapse that a failed payment began, whose
// caller's role it reads, for team_seats=true, which counts the Team's seats as they
// stand, and for a network whose log is with us: whether a device moved it here, and if
// so whether its files are taken. With them how many devices the network may have
// connected and has (NetworkDeviceLimits), one Redis read, and when its first days with
// their lower limits end (NetworkFirstDaysLimits), one row by its key.
// After a plan's end, what becomes of the network's files (NetworkPlanEndLimits), read by
// its key too, so that a payment, a move home and the deletion show at the next request.
// Whether its storage can go home (NetworkStorageHomeLimits), as fresh, and whether a log that went home is back
// (NetworkDeviceQuotaLimits).
// And, once the database was restored, since when it lacks what was written
// (DatabaseRestoredSinceMs), from sidecar.yml.
func GetSidecarLimits(w http.ResponseWriter, r *http.Request) {
	impl := func(clientSession *session.ClientSession) (*sidecarLimitsResult, error) {
		networkId := clientSession.ByJwt.NetworkId
		counted, storedByteTime := model.NetworkDeviceQuotaLimits(clientSession.Ctx, networkId)
		graceReason := model.NetworkGraceReasonForClient(clientSession.Ctx, networkId, counted.GraceKind, clientSession.ByJwt.ClientId)
		limits := model.NetworkStorageLimits(clientSession.Ctx, networkId, counted)
		limits = model.NetworkDeviceLimits(clientSession.Ctx, networkId, model.NetworkBilledLimits(clientSession.Ctx, networkId, limits))
		limits = model.NetworkFirstDaysLimits(clientSession.Ctx, networkId, limits)
		limits = model.NetworkPlanEndLimits(clientSession.Ctx, networkId, limits)
		limits = model.NetworkStorageHomeLimits(clientSession.Ctx, networkId, limits)
		result := &sidecarLimitsResult{
			QuotaLimits:    model.NetworkLogMoveLimits(limits),
			StoredByteTime: storedByteTime,
			GraceReason:    graceReason,

			RestoredSinceMs: model.DatabaseRestoredSinceMs(),
			StorageOffered:  model.NetworkStorageOffered(clientSession.Ctx, networkId),
		}
		if r.URL.Query().Get("team_seats") == "true" {
			result.TeamSeats = model.TeamSeatRoomForClient(clientSession.Ctx, networkId, clientSession.ByJwt.ClientId)
		}
		return result, nil
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}
