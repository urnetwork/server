package feedback

// The service's token check (SUP-M13-08; FEEDBACK-SYSTEM.md section 5, DESIGN-COMPUTE §28.10, D-SUP-7): every route
// answers 401 without a service token of the feedback audience, which the token exchange mints for a
// sidecar's client (oauth's exchange_scopes.go, sidecar.AclFeedbackScopes) and the device's support client holds,
// never an agent (R-CTX-9).
//
// The check is the one every DESIGN service makes of the exchange's bearer (§7.8), as computeservice makes its own:
// the token's signature under the svc- key set, its issuer, its one audience and its expiry, through the host's
// Authenticator; the exchange checked the client key's DPoP proof once, at the mint, and bound the token to the
// sidecar it names (ur_sidecar_id). A token naming no sidecar is bound to no sidecar's key, so it is refused 401. A
// DPoP proof on each request, bound by cnf.jkt, waits with computeservice's (compute-plan-compute-token-dpop,
// QD-1239), as do rev/ objects, which this block reads none of: a token lives 15 minutes and the exchange refuses a
// sidecar out of standing.
//
// Who the caller is comes from the token alone, never from a body (SUP-M13-08's trap):
//
//	the network      network_id
//	the sender       ur_sidecar_id and ur_client_id
//	the thread       member_id: the device's member, or an enclave's or a tagged sidecar's sponsor (§28.11); none for
//	                 the network's indexer enclave, whose token carries feedback:auto alone
//	the scopes       feedback:send, feedback:auto, feedback:read:own (scope=mine) and feedback:read:member
//	                 (scope=member); a tagged sidecar can omit feedback:read:own, so a send grant without
//	                 feedback:read:member must keep the same restrictions
//
// A token whose scopes the exchange never mints together, or that names no member where its scopes file in a thread,
// is refused 401 as well.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The audience a feedback token names (§28.10): the service's own origin, https://feedback.<domain>, at the exchange.
const FeedbackAudience = "feedback"

// The scopes a feedback token may carry, as the exchange's table names them (sidecar.AclFeedbackScopes).
var feedbackScopes = []string{
	sidecar.AclFeedbackScopeSend,
	sidecar.AclFeedbackScopeAuto,
	sidecar.AclFeedbackScopeReadOwn,
	sidecar.AclFeedbackScopeReadMember,
}

// A request without a token the service honors: 401, and nothing about why beyond the class.
var errFeedbackUnauthorized = errors.New("feedback: unauthorized")

// Who a request is, from its verified token. Immutable once built.
type FeedbackCaller struct {
	// The token's, as the Authenticator verified it.
	Principal *sidecar.Principal
	NetworkId server.Id
	ClientId  server.Id
	// The sidecar the token is bound to: every post is filed as this sender's.
	SidecarId server.Id
	// The member whose thread the caller files in and reads: nil for the indexer enclave, which files in none.
	MemberId *server.Id
	// Apply the tagged sender restrictions to partial grants without member authority.
	Tagged bool
	// The feedback scopes the token carries.
	scopes []string
}

// Whether the token carries scope.
func (self *FeedbackCaller) Has(scope string) bool {
	return slices.Contains(self.scopes, scope)
}

// The token of an Authorization header, "" for none.
func feedbackBearer(request *http.Request) string {
	value := request.Header.Get("Authorization")
	token, ok := strings.CutPrefix(value, "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// The caller a request's token names: errFeedbackUnauthorized for no token, a token the Authenticator refuses, or one
// whose claims the exchange never mints; any other error when the Authenticator cannot tell, which answers 503.
func feedbackCallerOf(ctx context.Context, authenticator sidecar.Authenticator, request *http.Request) (*FeedbackCaller, error) {
	if authenticator == nil {
		return nil, errors.New("feedback: no authenticator")
	}
	token := feedbackBearer(request)
	if token == "" {
		return nil, fmt.Errorf("%w: no token", errFeedbackUnauthorized)
	}
	principal, err := authenticator.Authenticate(ctx, FeedbackAudience, token)
	if err != nil {
		if errors.Is(err, sidecar.ErrAuthenticationRefused) {
			return nil, fmt.Errorf("%w: the token is refused", errFeedbackUnauthorized)
		}
		return nil, err
	}
	return feedbackCallerOfPrincipal(principal)
}

// The caller a verified principal names, per the file header.
func feedbackCallerOfPrincipal(principal *sidecar.Principal) (*FeedbackCaller, error) {
	if principal == nil || principal.Audience != FeedbackAudience {
		return nil, fmt.Errorf("%w: another audience", errFeedbackUnauthorized)
	}
	if principal.SidecarId == nil {
		return nil, fmt.Errorf("%w: a token bound to no sidecar", errFeedbackUnauthorized)
	}
	caller := &FeedbackCaller{
		Principal: principal,
		NetworkId: server.Id(principal.NetworkId),
		ClientId:  server.Id(principal.ClientId),
		SidecarId: server.Id(*principal.SidecarId),
		scopes:    []string{},
	}
	for _, scope := range principal.Scopes {
		if slices.Contains(feedbackScopes, scope) && !slices.Contains(caller.scopes, scope) {
			caller.scopes = append(caller.scopes, scope)
		}
	}
	if len(caller.scopes) == 0 {
		return nil, fmt.Errorf("%w: no feedback scope", errFeedbackUnauthorized)
	}
	if principal.MemberId != nil {
		memberId := server.Id(*principal.MemberId)
		caller.MemberId = &memberId
	}
	autoAlone := len(caller.scopes) == 1 && caller.Has(sidecar.AclFeedbackScopeAuto)
	switch {
	case caller.MemberId == nil && !autoAlone:
		// only the indexer enclave files in no thread, and it sends enumerated reports alone
		return nil, fmt.Errorf("%w: no member's thread", errFeedbackUnauthorized)
	case caller.Has(sidecar.AclFeedbackScopeReadMember) && !caller.Has(sidecar.AclFeedbackScopeReadOwn):
		return nil, fmt.Errorf("%w: scopes the exchange never mints together", errFeedbackUnauthorized)
	}
	caller.Tagged = !caller.Has(sidecar.AclFeedbackScopeReadMember) &&
		(caller.Has(sidecar.AclFeedbackScopeSend) || caller.Has(sidecar.AclFeedbackScopeReadOwn))
	return caller, nil
}
