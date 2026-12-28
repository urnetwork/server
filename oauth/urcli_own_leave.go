package oauth

// `ur team leave` for every member of a team (§7.5's Leaving; owner decision 1431). Like `ur login`'s own key
// (urcli_own_key.go), it is one consented command, POST /network/member-leave, that every role may run, while the
// consent page's four routes ask the keys permission of a team member. These recognizers let the role gate admit a
// member whose role lacks it to the consent of that one command, and only where it names the member's own membership of
// the team they are signed in to. The admin token it leads to has the member_leave scope, which reaches that route
// alone, names the command's digest, is spent once and lives for minutes.

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Whether request asks for the one command that ends memberId's membership of networkId: ur-cli under the member_leave
// scope alone, its details naming POST /network/member-leave with a body that the route takes and that names both.
func isUrcliOwnLeaveRequest(request *AuthorizationRequest, networkId server.Id, memberId server.Id) bool {
	if request.ClientId != UrcliClientId || !slices.Equal(request.Scopes, []string{UrcliScopeMemberLeave}) {
		return false
	}
	details, err := sidecar.ParseAdminCommandDetails(request.AuthorizationDetails)
	if err != nil {
		return false
	}
	command := details.Command()
	if command.Method != http.MethodPost || command.Path != "/network/member-leave" ||
		validateUrcliCommand(command, DefaultUrcliSettings()) != nil {
		return false
	}
	named := &struct {
		NetworkId server.Id `json:"network_id"`
		MemberId  server.Id `json:"member_id"`
	}{}
	return json.Unmarshal(command.Body, named) == nil && named.NetworkId == networkId && named.MemberId == memberId
}

// Lets the role gate admit memberId to POST /oauth/consent and POST /oauth/authorize for the command that ends its own
// membership of networkId, read from the consent request in the body.
func IsUrcliOwnLeaveRequest(r *http.Request, networkId server.Id, memberId server.Id) bool {
	body, ok := readUrcliConsentBody(r)
	if !ok {
		return false
	}
	request := &ConsentRequest{}
	return json.Unmarshal(body, request) == nil && isUrcliOwnLeaveRequest(request.authorizationRequest(), networkId, memberId)
}

// IsUrcliOwnLeaveRequest's check for the device grant's consent page, POST /oauth/device_consent and POST
// /oauth/device_approve.
func IsUrcliOwnLeaveDeviceRequest(r *http.Request, networkId server.Id, memberId server.Id) bool {
	request := waitingUrcliDeviceRequest(r)
	return request != nil && isUrcliOwnLeaveRequest(request, networkId, memberId)
}
