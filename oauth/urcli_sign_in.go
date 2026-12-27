package oauth

// A terminal's sign-in (controller/terminal_sign_in_controller.go): ur-cli's one command POST /auth/terminal-sign-in
// {minutes}, under the sign_in scope alone. It is approved as every ur-cli command is: a sign-in on the consent page no
// older than UrcliSettings.MaxAuthAge, the command shown beside the code of the terminal that asked, a receipt of that
// screen, and a token bound to that terminal's key. The token reaches that one route, lives for minutes and is spent
// once.
//
//	every role   a person signs in as themselves whatever their role in a team, while the consent page's four routes ask
//	             the keys permission of a team member. IsUrcliSignInRequest and IsUrcliSignInDeviceRequest let the role
//	             gate admit them to the consent of this one command, as urcli_own_key.go does for `ur login`
//	team's IdP   a team may take its own IdP's sign-in alone, so the consent has to say whether it came through it. Only
//	             the server knows that: a request that is approved by such a sign-in is stored under sign_in_team in the
//	             place of sign_in, which no request may ask for
//	not again    a terminal's own sign-in approves nothing on the consent page (api/route_terminal_sign_in.go), so one
//	             never opens the next

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
)

// The route of the one command.
const urcliSignInPath = "/auth/terminal-sign-in"

// Whether scopes are a terminal's sign-in's, either way it was approved.
func urcliSignInScopes(scopes []string) bool {
	return len(scopes) == 1 && (scopes[0] == UrcliScopeSignIn || scopes[0] == model.AdminTokenScopeSignInTeam)
}

// The scope that user's approval stores for a request of scope: the same, but for a terminal's sign-in approved by the
// sign-in of the team's own IdP.
func urcliApprovedScope(scope string, user *AuthorizingUser) string {
	if scope == UrcliScopeSignIn && user.TeamIdp {
		return model.AdminTokenScopeSignInTeam
	}
	return scope
}

// urcliApprovedScope of each of a device authorization's, in a new slice.
func urcliApprovedScopes(scopes []string, user *AuthorizingUser) []string {
	approved := make([]string, len(scopes))
	for i, scope := range scopes {
		approved[i] = urcliApprovedScope(scope, user)
	}
	return approved
}

// Whether request asks for a terminal's sign-in and nothing else.
func isUrcliSignInRequest(request *AuthorizationRequest) bool {
	if request.ClientId != UrcliClientId || !slices.Equal(request.Scopes, []string{UrcliScopeSignIn}) {
		return false
	}
	details, err := sidecar.ParseAdminCommandDetails(request.AuthorizationDetails)
	if err != nil {
		return false
	}
	command := details.Command()
	return command.Method == http.MethodPost && command.Path == urcliSignInPath &&
		validateUrcliCommand(command, DefaultUrcliSettings()) == nil
}

// Lets the role gate admit a team member whose role lacks the keys permission to POST /oauth/consent and POST
// /oauth/authorize for a terminal's sign-in, read from the consent request in the body.
func IsUrcliSignInRequest(r *http.Request) bool {
	body, ok := readUrcliConsentBody(r)
	if !ok {
		return false
	}
	request := &ConsentRequest{}
	return json.Unmarshal(body, request) == nil && isUrcliSignInRequest(request.authorizationRequest())
}

// IsUrcliSignInRequest's check for the device grant's consent page, POST /oauth/device_consent and POST
// /oauth/device_approve.
func IsUrcliSignInDeviceRequest(r *http.Request) bool {
	request := waitingUrcliDeviceRequest(r)
	return request != nil && isUrcliSignInRequest(request)
}
