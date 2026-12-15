package handlers

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// GET /sidecar/availability (AN-2) reads the rollout for the authenticated
// network from configuration, with the api's usual credential validation.
func GetSidecarAvailability(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapRequireAuth(getSidecarAvailability, w, r)
}

// Narrows authenticated network-class identities to a network sign-in JWT.
func getSidecarAvailability(clientSession *session.ClientSession) (*model.SidecarAvailabilityResult, error) {
	if clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.NetworkId == (server.Id{}) {
		return nil, fmt.Errorf("%d Not authorized.", http.StatusUnauthorized)
	}
	byJwt := clientSession.ByJwt
	if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity ||
		byJwt.ClientId != nil || byJwt.DeviceId != nil || byJwt.StrictExp || byJwt.LagGuest || byJwt.ApiKeyId != nil {
		return nil, fmt.Errorf("%d A network sign-in token is required.", http.StatusForbidden)
	}
	return model.GetSidecarAvailability(byJwt.NetworkId), nil
}
