package oauth

// `ur`'s one-command sign-in for a member of a team whose role lacks the keys permission (§7.5, §7.8): an Auditor reads the
// record, a billing admin the bill, and the holder of an own role invites. The consent page's four routes ask the keys
// permission, since in general they grant an OAuth client access. ur-cli's consent grants one command, whose digest its
// admin token names, which is spent once and lives for minutes, and the token names the member, so the command's own route
// asks their role again. The role gate therefore admits a member to the consent of a command whose own route their role
// permits, and to no other.

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"
)

// The route of the one command that request asks for, as the api names its routes ("GET /network/members"): "" for anything
// but ur-cli's admin command under the all scope that ur-cli may run. `ur login`'s key, the person's leaving and their
// sign-in have scopes and recognizers of their own.
func urcliRoleCommandRoute(request *AuthorizationRequest) string {
	if request.ClientId != UrcliClientId || !slices.Equal(request.Scopes, []string{UrcliScopeAll}) {
		return ""
	}
	details, err := sidecar.ParseAdminCommandDetails(request.AuthorizationDetails)
	if err != nil {
		return ""
	}
	command := details.Command()
	if urcliCommandScope(command) != UrcliScopeAll || validateUrcliCommand(command, DefaultUrcliSettings()) != nil {
		return ""
	}
	return command.Method + " " + command.Path
}

// urcliRoleCommandRoute of the consent request in the body, for POST /oauth/consent and POST /oauth/authorize.
func UrcliRoleCommandRoute(r *http.Request) string {
	body, ok := readUrcliConsentBody(r)
	if !ok {
		return ""
	}
	request := &ConsentRequest{}
	if json.Unmarshal(body, request) != nil {
		return ""
	}
	return urcliRoleCommandRoute(request.authorizationRequest())
}

// UrcliRoleCommandRoute for the device grant's consent page, POST /oauth/device_consent and POST /oauth/device_approve.
func UrcliRoleCommandDeviceRoute(r *http.Request) string {
	request := waitingUrcliDeviceRequest(r)
	if request == nil {
		return ""
	}
	return urcliRoleCommandRoute(request)
}
