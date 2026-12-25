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
}

// GET /sidecar/limits (DESIGN.md 20.7, 20.14): the caller's network's QuotaLimits, its
// tier and every limit after its network_sidecar_limit rows, for local pre-checks, and
// the reason for a grace where the caller's person may see the network's billing.
// Client class on §7.4's strict_exp allowlist (api/route_authz.go). Reads no Postgres
// once the tier and the row snapshot are warm (R-QUOTA-5), but for a network in a lapse
// that a failed payment began, whose caller's role it reads.
func GetSidecarLimits(w http.ResponseWriter, r *http.Request) {
	impl := func(clientSession *session.ClientSession) (*sidecarLimitsResult, error) {
		networkId := clientSession.ByJwt.NetworkId
		limits, storedByteTime := model.NetworkQuotaLimitsCounted(clientSession.Ctx, networkId)
		return &sidecarLimitsResult{
			QuotaLimits:    limits,
			StoredByteTime: storedByteTime,
			GraceReason:    model.NetworkGraceReasonForClient(clientSession.Ctx, networkId, limits.GraceKind, clientSession.ByJwt.ClientId),
		}, nil
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}
