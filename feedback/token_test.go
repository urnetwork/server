package feedback

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecarhost"
)

// The service's check of the exchange's token, under the block's own verifier (sidecarhost's Authenticator over the
// svc- set): the token is bound to the sidecar whose client key's DPoP proof the exchange checked at the mint, so a
// token naming no sidecar, another audience's, or one signed by another set is refused 401. A DPoP proof on each
// request waits with computeservice's (QD-1239); this holds the binding the mint made.
func TestFeedbackServiceChecksDpopBinding(t *testing.T) {
	t.Cleanup(oauth.Testing_SetIssuer("https://auth.feedback.example"))
	t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService)))
	verifier, err := oauth.NewServiceTokenVerifier(&oauth.PublicJwksDocument{
		Issuer: "https://auth.feedback.example",
		Keys:   oauth.PublicJwks(oauth.SignerKeySetService).Keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	authenticator := sidecarhost.NewAuthenticatorWithVerifier(verifier)
	networkId, clientId, sidecarId, memberId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	mint := func(audience string, sidecarId *server.Id, scopes ...string) string {
		token, _, err := oauth.MintServiceToken(&oauth.MintServiceTokenArgs{
			Audience:  audience,
			Scopes:    scopes,
			NetworkId: networkId,
			ClientId:  clientId,
			SidecarId: sidecarId,
			MemberId:  &memberId,
		})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	callerOf := func(token string) (*FeedbackCaller, error) {
		request := httptest.NewRequest("GET", "/v1/events?scope=member", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		return feedbackCallerOf(context.Background(), authenticator, request)
	}

	caller, err := callerOf(mint(FeedbackAudience, &sidecarId, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember))
	if err != nil {
		t.Fatal(err)
	}
	if caller.SidecarId != sidecarId || caller.NetworkId != networkId || caller.ClientId != clientId || caller.MemberId == nil || *caller.MemberId != memberId {
		t.Fatalf("the token names %+v", caller)
	}
	// bound to no sidecar: no key's proof stands behind it
	if _, err := callerOf(mint(FeedbackAudience, nil, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn)); !errors.Is(err, errFeedbackUnauthorized) {
		t.Fatalf("a token bound to no sidecar: %v", err)
	}
	// another audience's token, valid there, is nothing here
	if _, err := callerOf(mint("gkm", &sidecarId)); !errors.Is(err, errFeedbackUnauthorized) {
		t.Fatalf("a gkm token: %v", err)
	}
	// a token of another set's keys
	token := mint(FeedbackAudience, &sidecarId, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn)
	t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService)))
	forged := mint(FeedbackAudience, &sidecarId, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn)
	if _, err := callerOf(forged); !errors.Is(err, errFeedbackUnauthorized) {
		t.Fatalf("a token of other keys: %v", err)
	}
	if _, err := callerOf(token); err != nil {
		t.Fatalf("the first set's token: %v", err)
	}
	if _, err := callerOf(token[:len(token)-4] + "AAAA"); !errors.Is(err, errFeedbackUnauthorized) {
		t.Fatalf("an altered token: %v", err)
	}
}
