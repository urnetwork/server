package oauth

// Account › Connected apps' applications (sidecar DESIGN.md §7.8; owner decision 1131): the list of what a person
// approved at the consent page, and the end of one (model's oauth_application_model.go keeps both).
//
//	listed   GET /oauth/applications: the caller's own in the network it is signed in to, and to a team's Owners and
//	         Admins every member's, each with who approved it
//	ended    POST /oauth/application-revoke: one application of one approver, in this network. The approval, the codes
//	         and every refresh token go first, and then the mark is set that stops the access tokens already issued.
//	         The answer comes only once both are there; a mark Redis did not take answers 503, and the same call again
//	         finishes it. Calling again is always safe
//	who      a person always ends its own, whatever its role is by now, and an Owner or Admin anyone's in the team, which
//	         an application.end admin event records
//	after    the application's renewal answers invalid_grant and its access token 401, so it asks the person again
//	remains  what an end does not reach, named in the answer only where it can apply: another resource that takes the
//	         application's tokens, such as the network's own MCP enclave, checks them without asking here, so one that
//	         was issued works there until it expires; and an MCP enclave the application could start keeps running,
//	         and is billed, until it is stopped. A published site is no application: POST /oauth/charge-grant-revoke
//	         ends the sign-in there (charge_grant.go)
//
// Only a person's own network credential calls either, as for charge grants (edgeAuthorizingUser).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	applicationUnknownError = "unknown_application"

	applicationUnknownMessage  = "No such application."
	applicationCallerMessage   = "Sign in to see the applications you connected."
	applicationClientMessage   = "Name the application's client_id."
	applicationOthersMessage   = "Only the team's Owners and Admins may disconnect an application somebody else connected."
	applicationUnmarkedMessage = "The application is not disconnected yet. Please try again."
)

// GET /oauth/applications, the last approved first.
type GetApplicationsResult struct {
	Applications []*Application `json:"applications"`
	// the caller sees every member's, as a team's Owner or Admin
	AllMembers bool `json:"all_members"`
}

// An application as one person connected it to this network.
type Application struct {
	ClientId string `json:"client_id"`
	// the name the application gave itself, and its site and where approving it sent the person, each under the consent
	// page's rules (client_trust.go): only a verified application is URnetwork's own, and any other's site is named
	// only where it is also where the person was sent
	ClientName   string   `json:"client_name,omitempty"`
	ClientUri    string   `json:"client_uri,omitempty"`
	Verified     bool     `json:"verified"`
	RedirectHost string   `json:"redirect_host,omitempty"`
	RedirectType string   `json:"redirect_type,omitempty"`
	Scopes       []string `json:"scopes"`
	// the last approval, and the last time the application renewed its access; no renew_time where it holds nothing to
	// renew with, so it gets back in only while the person is there
	ApproveTime time.Time  `json:"approve_time"`
	RenewTime   *time.Time `json:"renew_time,omitempty"`
	// who approved it, and whether that is the caller
	UserId   server.Id  `json:"user_id"`
	MemberId *server.Id `json:"member_id,omitempty"`
	Email    string     `json:"email,omitempty"`
	Own      bool       `json:"own"`
}

type RevokeApplicationArgs struct {
	ClientId string `json:"client_id"`
	// the approver, absent for the caller itself
	UserId *server.Id `json:"user_id,omitempty"`
}

type RevokeApplicationResult struct {
	// whether this call ended anything: false where an earlier one had, or nothing was connected
	Ended bool `json:"ended"`
	// what the end does not reach, absent where nothing is left
	Remains *ApplicationRemains `json:"remains,omitempty"`
	Error   *ApplicationError   `json:"error,omitempty"`
}

type ApplicationRemains struct {
	// other resources that take a token the application was already issued, each until it expires
	Resources []*ApplicationRemainingResource `json:"resources,omitempty"`
	// the approval let the application start the network's MCP enclave. One that runs keeps running, and is billed,
	// until it is stopped
	McpEnclave bool `json:"mcp_enclave,omitempty"`
}

type ApplicationRemainingResource struct {
	Resource  string    `json:"resource"`
	UntilTime time.Time `json:"until_time"`
}

type ApplicationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The caller, and whether it may see and end every member's applications.
func applicationCaller(clientSession *session.ClientSession) (user *AuthorizingUser, allMembers bool, err error) {
	user = edgeAuthorizingUser(clientSession)
	if user == nil {
		return nil, false, fmt.Errorf("%d %s", http.StatusForbidden, applicationCallerMessage)
	}
	if model.NetworkIsTeam(clientSession.Ctx, user.NetworkId) {
		member := model.GetNetworkMemberOfUser(clientSession.Ctx, user.NetworkId, user.UserId)
		allMembers = member != nil && applicationsOfAllMembers(member)
	}
	return user, allMembers, nil
}

// Owners and Admins, who alone manage the team's members (§7.5).
func applicationsOfAllMembers(member *model.NetworkMember) bool {
	return !member.Pending && member.Access().Permits(model.RolePermissionMembers)
}

// GET /oauth/applications (see the file header).
func GetApplications(clientSession *session.ClientSession) (*GetApplicationsResult, error) {
	user, allMembers, err := applicationCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	userIds := []server.Id{user.UserId}
	members := map[server.Id]*model.NetworkMember{}
	if allMembers {
		for _, member := range model.ListNetworkMembers(ctx, user.NetworkId) {
			members[member.UserId] = member
			if member.UserId != user.UserId {
				userIds = append(userIds, member.UserId)
			}
		}
	} else if member := model.GetNetworkMemberOfUser(ctx, user.NetworkId, user.UserId); member != nil {
		members[member.UserId] = member
	}

	result := &GetApplicationsResult{Applications: []*Application{}, AllMembers: allMembers}
	clients := map[string]*Client{}
	for _, held := range model.ListOauthApplications(ctx, user.NetworkId, userIds, server.NowUtc()) {
		client, ok := clients[held.ClientId]
		if !ok {
			// as stored: a list fetches no metadata document
			client = loadClient(ctx, held.ClientId)
			clients[held.ClientId] = client
		}
		application := &Application{
			ClientId:    held.ClientId,
			Scopes:      held.Scopes,
			ApproveTime: held.ApproveTime.UTC(),
			UserId:      held.UserId,
			Own:         held.UserId == user.UserId,
		}
		if held.RenewTime != nil {
			renewTime := held.RenewTime.UTC()
			application.RenewTime = &renewTime
		}
		if client != nil {
			application.describeClient(client)
		}
		if member := members[held.UserId]; member != nil {
			memberId := member.MemberId
			application.MemberId = &memberId
			if member.Email != nil {
				application.Email = *member.Email
			}
		}
		result.Applications = append(result.Applications, application)
	}
	return result, nil
}

// Names the client as the consent page does for one redirect, for all the client registered: a site or a host that
// holds for some of them only is left out, since which one an approval used is not kept.
func (self *Application) describeClient(client *Client) {
	self.ClientName = client.ClientName
	self.Verified = client.Verified()
	for i, redirectUri := range client.RedirectUris {
		described := &ConsentResult{}
		described.describeClient(client, redirectUri)
		if i == 0 {
			self.ClientUri = described.ClientUri
			self.RedirectHost = described.RedirectHost
			self.RedirectType = described.RedirectType
			continue
		}
		if self.ClientUri != described.ClientUri {
			self.ClientUri = ""
		}
		if self.RedirectHost != described.RedirectHost || self.RedirectType != described.RedirectType {
			self.RedirectHost, self.RedirectType = "", ""
		}
	}
}

// POST /oauth/application-revoke (see the file header).
func RevokeApplication(args *RevokeApplicationArgs, clientSession *session.ClientSession) (*RevokeApplicationResult, error) {
	user, _, err := applicationCaller(clientSession)
	if err != nil {
		return nil, err
	}
	if args.ClientId == "" {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, applicationClientMessage)
	}
	ctx := clientSession.Ctx
	approverUserId := user.UserId
	if args.UserId != nil {
		approverUserId = *args.UserId
	}
	now := server.NowUtc()
	var ended *model.EndedOauthApplications
	refused := false
	server.Tx(ctx, func(tx server.PgTx) {
		ended, refused = nil, false
		// an approval holds it shared, so one either commits before and is ended here, or waits and is a new one
		server.Raise(session.LockSessionLifecycle(ctx, tx, user.NetworkId, true))
		if approverUserId != user.UserId {
			caller := model.GetNetworkMemberOfUserInTx(ctx, tx, user.NetworkId, user.UserId)
			if caller == nil || !applicationsOfAllMembers(caller) {
				refused = true
				return
			}
		}
		ended = model.EndOauthApplicationsInTx(ctx, tx, user.NetworkId, approverUserId, args.ClientId, now)
		if approverUserId != user.UserId && 0 < len(ended.ClientIds) {
			var targetId *server.Id
			if target := model.GetNetworkMemberOfUserInTx(ctx, tx, user.NetworkId, approverUserId); target != nil {
				targetId = &target.MemberId
			}
			model.AddAdminEventInTx(ctx, tx, model.NewSessionAdminEvent(clientSession, model.AdminEventActionApplicationEnd, model.AdminEventTargetMember, targetId))
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, applicationOthersMessage)
	}

	if len(ended.ClientIds) == 0 && len(ended.Resources) == 0 && loadClient(ctx, args.ClientId) == nil {
		// nobody registered it and nothing was issued to it here. One that is held is ended whether or not its
		// registration is still there, since the list shows it
		return &RevokeApplicationResult{
			Error: &ApplicationError{Code: applicationUnknownError, Message: applicationUnknownMessage},
		}, nil
	}

	if err := model.SetOauthApplicationsEndMark(ctx, ended.End); err != nil {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, applicationUnmarkedMessage)
	}
	return &RevokeApplicationResult{
		Ended:   0 < len(ended.ClientIds),
		Remains: applicationRemains(ended, now),
	}, nil
}

// What the end does not reach, nil for nothing.
func applicationRemains(ended *model.EndedOauthApplications, now time.Time) *ApplicationRemains {
	remains := &ApplicationRemains{McpEnclave: HasScope(ended.Scopes, ScopeMcpEnclave)}
	for _, resource := range ended.Resources {
		if resource.Resource == DefaultResource {
			// the MCP server reads the mark
			continue
		}
		untilTime := resource.LastTokenTime.Add(DefaultGrantTokenSettings().AccessTokenDuration)
		if now.Before(untilTime) {
			remains.Resources = append(remains.Resources, &ApplicationRemainingResource{
				Resource:  resource.Resource,
				UntilTime: untilTime.UTC(),
			})
		}
	}
	if len(remains.Resources) == 0 && !remains.McpEnclave {
		return nil
	}
	return remains
}

// An access token whose application was ended since it was issued.
var ErrApplicationEnded = fmt.Errorf("%w: the application was disconnected", ErrInvalidToken)

// Whether the end of a token's application could not be read, so whether the token still stands is unknown. The token
// is refused for now, as a charge bind whose mark could not be read is (tlsedge's charge_rpc.go).
var ErrApplicationUnread = errors.New("whether the application was disconnected could not be read")

// Checks a verified access token against the ends of its application: nil for one that stands, else ErrApplicationEnded
// or ErrApplicationUnread. Every resource that can ask here does so at each request, past VerifyAccessToken.
func CheckApplicationStands(ctx context.Context, claims *AccessTokenClaims) error {
	userId, err := server.ParseId(claims.Subject)
	if err != nil {
		return fmt.Errorf("%w: the subject is not a user id", ErrInvalidToken)
	}
	if claims.IssuedAt == nil {
		return fmt.Errorf("%w: no issue time", ErrInvalidToken)
	}
	ended, err := model.OauthApplicationEnded(ctx, claims.NetworkId, userId, claims.ClientId, claims.IssuedAt.Time)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrApplicationUnread, err)
	}
	if ended {
		return ErrApplicationEnded
	}
	return nil
}
