package session

// What a route may still tell a client whose credential api refuses because it ended the client: a sidecar's own signed
// removal (§5.6; config_removed_controller.go). Nothing here authenticates: the caller has the refusal already and
// answers a refusal.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/urnetwork/server"
)

// The claims of the client credential req presented and authErr refused, nil unless api signed it, it is unexpired, and
// it was refused only because its client or its session was ended.
func RefusedClientByJwt(ctx context.Context, req *http.Request, authErr error) *ByJwt {
	if !errors.Is(authErr, ErrByJwtInactive) && !errors.Is(authErr, ErrSessionRevoked) {
		return nil
	}
	byJwtSigned, ok := strings.CutPrefix(req.Header.Get("Authorization"), authBearerPrefix)
	if !ok {
		return nil
	}
	byJwt, err := ParseByJwtForAudience(ctx, byJwtSigned, ByJwtAudienceApi)
	if err != nil || byJwt.ClientId == nil || validateSessionHorizon(byJwt, server.NowUtc()) != nil {
		return nil
	}
	return byJwt
}
