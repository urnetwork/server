package oauth

import (
	"context"
	"errors"
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What a limited sign-in (session/limited_sign_in.go) approves at the consent
// page. POST /oauth/authorize serves three things, so its handler decides and not
// the route's gate (api/route_limited.go):
//
//   - ur-cli's command administers the network, so it asks for a recent sign-in;
//   - an application asks for one the first time, and when it wants more than the
//     person approved before. An approval that is remembered goes through;
//   - a visitor's sign-in at a published site goes through, unless it accepts a
//     charge that the person has not accepted at that site before.
//
// The two calls that only show what is asked (POST /oauth/consent and POST
// /oauth/device_consent) serve a limited sign-in as any other.

// Whether the request asks a limited sign-in for more than it may approve.
func limitedSignInMustSignInAgain(ctx context.Context, clientAddress string, request *AuthorizationRequest, byJwt *session.ByJwt) (bool, error) {
	if request.ClientId == UrcliClientId {
		return true, nil
	}
	origin, edge, err := resolveEdgeOrigin(ctx, request.ClientId)
	if err != nil {
		return false, err
	}
	if !edge {
		// read as the consent page read it: a request without a scope asks the
		// client's own, and a client id may name a metadata document
		client, err := ValidateAuthorizationRequest(withCimdFetchCaller(ctx, clientAddress), request)
		if err != nil {
			return false, err
		}
		return !ConsentSatisfies(ctx, byJwt.UserId, client.ClientId, FilterSupportedScopes(request.Scopes)), nil
	}
	if request.AcceptCharge == nil || !*request.AcceptCharge {
		return false, nil
	}
	remembered := model.GetTlsSignIn(ctx, byJwt.UserId, origin.Origin)
	return remembered == nil || remembered.NetworkId != byJwt.NetworkId || !remembered.AcceptCharge, nil
}

// Answers 403 sign_in_again as every other route does, and reports whether it
// answered: false for a session that is no limited sign-in or may approve this.
func refuseLimitedSignInApproval(w http.ResponseWriter, clientSession *session.ClientSession, request *AuthorizationRequest) bool {
	if !clientSession.LimitedSignIn() {
		return false
	}
	refused, err := limitedSignInMustSignInAgain(clientSession.Ctx, clientSession.ClientAddress, request, clientSession.ByJwt)
	if err != nil {
		writeGrantError(w, err)
		return true
	}
	if !refused {
		return false
	}
	var refusal *session.SessionError
	if !errors.As(session.SignInAgainRequired(), &refusal) {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return true
	}
	writeJson(w, refusal.Status, refusal.HttpErrorResultBody())
	return true
}
