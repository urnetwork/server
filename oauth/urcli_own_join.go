package oauth

// `ur login --invite` for a person who is a member of a team already (§7.5's accept): of another team, or of this one,
// whose first device comes in by the same link after the person accepted it elsewhere (owner decision 1126). Like `ur
// login`'s own key (urcli_own_key.go), it is one consented command, POST /network/member-invite-accept, that every role
// may run, while the consent page's four routes ask the keys permission of a team member. These recognizers let the role
// gate admit a member whose role lacks it to the consent of that one command. It names the invitation and its bearer's
// hash, and api joins only the person whose address it was sent to. A sign-in that a team's IdP gave isn't the person's
// own (session/team_sign_in.go), so the gate doesn't ask them for one.

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"
)

// The route of the one command.
const urcliInviteAcceptPath = "/network/member-invite-accept"

// Whether request asks for the one command that accepts an invitation: ur-cli under the all scope, which that route
// takes, its details naming the route with a body that it takes.
func isUrcliInviteAcceptRequest(request *AuthorizationRequest) bool {
	if request.ClientId != UrcliClientId || !slices.Equal(request.Scopes, []string{UrcliScopeAll}) {
		return false
	}
	details, err := sidecar.ParseAdminCommandDetails(request.AuthorizationDetails)
	if err != nil {
		return false
	}
	command := details.Command()
	return command.Method == http.MethodPost && command.Path == urcliInviteAcceptPath &&
		validateUrcliCommand(command, DefaultUrcliSettings()) == nil
}

// Lets the role gate admit a team member whose role lacks the keys permission to POST /oauth/consent and POST
// /oauth/authorize for the acceptance of an invitation, read from the consent request in the body.
func IsUrcliInviteAcceptRequest(r *http.Request) bool {
	body, ok := readUrcliConsentBody(r)
	if !ok {
		return false
	}
	request := &ConsentRequest{}
	return json.Unmarshal(body, request) == nil && isUrcliInviteAcceptRequest(request.authorizationRequest())
}

// IsUrcliInviteAcceptRequest's check for the device grant's consent page, POST /oauth/device_consent and POST
// /oauth/device_approve.
func IsUrcliInviteAcceptDeviceRequest(r *http.Request) bool {
	request := waitingUrcliDeviceRequest(r)
	return request != nil && isUrcliInviteAcceptRequest(request)
}
