package controller

// POST /auth/sso-sign-in (§7.6): the end of a sign-in through a team's IdP, by
// the app that began it. The callback left what it verified under a code
// (network_sso_controller.go); the app redeems the code with the verifier of its
// challenge, so a code read from the browser, a forwarded link or a second
// browser signs nobody in.
//
//	address    an identity that belongs to nobody yet needs an address of one
//	           of the team's verified domains, or it is refused other_address
//	unlinked   an identity the server has not seen links to nobody by itself:
//	           the answer is link_required, with a new code for the same
//	           sign-in, which ends when the first one would have
//	link       the app sends that code with link and the person's own sign-in,
//	           which the identity then belongs to (D-TEAM-23). A credential that
//	           a team's IdP gave is no such sign-in, since an IdP answers for its
//	           own team alone; nor is a client's, a key's or a guest's. It
//	           changes how the person signs in, so it asks for a recent sign-in
//	pending    a first sign-in to the team waits for an admin's device: no
//	           credential
//	signed in  a live member's credential for the team alone
//
// Every code is redeemed once, whatever comes of it.

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type NetworkSsoSignInArgs struct {
	Code string `json:"code"`
	// of the challenge the app sent with POST /auth/sso-discover
	CodeVerifier string `json:"code_verifier"`
	// links an identity that belongs to nobody yet to the caller's account
	Link bool `json:"link,omitempty"`
}

// Never the code or the verifier.
func (self *NetworkSsoSignInArgs) String() string {
	return "NetworkSsoSignInArgs{}"
}

// As String, for %#v.
func (self *NetworkSsoSignInArgs) GoString() string {
	return self.String()
}

// What comes of a sign-in: a credential, or what is still missing.
type NetworkSsoSignInResult struct {
	// the member's network credential for the team
	ByJwt string `json:"by_jwt,omitempty"`
	// the team, once the identity is verified
	NetworkId   *server.Id `json:"network_id,omitempty"`
	NetworkName string     `json:"network_name,omitempty"`
	// an admin of the team has to let the person in
	Pending bool `json:"pending,omitempty"`
	// this sign-in linked the identity to the caller's account
	Linked bool `json:"linked,omitempty"`
	// the identity belongs to no account yet: the person signs in to their own
	// and the app sends link_code with link
	LinkRequired bool             `json:"link_required,omitempty"`
	LinkCode     string           `json:"link_code,omitempty"`
	Error        *NetworkSsoError `json:"error,omitempty"`
}

// Never the credential or the code.
func (self *NetworkSsoSignInResult) String() string {
	return "NetworkSsoSignInResult{}"
}

// As String, for %#v.
func (self *NetworkSsoSignInResult) GoString() string {
	return self.String()
}

func refuseNetworkSsoSignIn(code string, message string) *NetworkSsoSignInResult {
	return &NetworkSsoSignInResult{Error: &NetworkSsoError{Code: code, Message: message}}
}

// The caller's account for linking, by its own sign-in; nil for a credential
// that is none.
func networkSsoLinkingUser(clientSession *session.ClientSession) (*server.Id, error) {
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil || byJwt.ApiKeyId != nil || byJwt.GuestMode || byJwt.LagGuest ||
		clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity {
		return nil, nil
	}
	viaIdp, err := byJwt.AuthenticatedWithTeamIdp(clientSession.Ctx)
	if err != nil || viaIdp {
		return nil, err
	}
	if clientSession.LimitedSignIn() {
		return nil, session.SignInAgainRequired()
	}
	userId := byJwt.UserId
	return &userId, nil
}

func NetworkSsoSignIn(args *NetworkSsoSignInArgs, clientSession *session.ClientSession) (*NetworkSsoSignInResult, error) {
	ctx := clientSession.Ctx
	store := model.CurrentNetworkSsoFlowStore()
	if store == nil {
		return nil, fmt.Errorf("%d Sign-in through an IdP is not available yet.", http.StatusServiceUnavailable)
	}
	var linkingUserId *server.Id
	if args.Link {
		// before the code is taken, so the same one serves once the person
		// has signed in
		var err error
		if linkingUserId, err = networkSsoLinkingUser(clientSession); err != nil {
			return nil, err
		}
		if linkingUserId == nil {
			return refuseNetworkSsoSignIn(NetworkSsoErrorOwnSignIn, "Sign in to your own URnetwork account first."), nil
		}
	}
	waiting, err := store.TakeSignIn(ctx, args.Code)
	if err != nil {
		return nil, err
	}
	if waiting == nil || subtle.ConstantTimeCompare([]byte(NetworkSsoCodeChallenge(args.CodeVerifier)), []byte(waiting.AppChallenge)) != 1 {
		return refuseNetworkSsoSignIn(NetworkSsoErrorExpired, "The sign-in expired or was already used. Start again."), nil
	}
	idp := model.GetNetworkIdp(ctx, waiting.IdpId)
	if idp == nil || idp.NetworkId != waiting.NetworkId {
		return refuseNetworkSsoSignIn(NetworkSsoErrorProviderGone, model.ErrNetworkSsoProviderGone.Error()), nil
	}
	settings := model.DefaultNetworkIdpSettings()
	var login *model.NetworkSsoLogin
	var loginErr error
	server.Tx(ctx, func(tx server.PgTx) {
		if !model.HoldNetworkIdpInTx(ctx, tx, idp.NetworkId, idp.IdpId) {
			login, loginErr = nil, model.ErrNetworkSsoProviderGone
			return
		}
		login, loginErr = model.ResolveNetworkSsoLoginInTx(ctx, tx, idp, waiting.Identity(), linkingUserId, server.NowUtc(), settings)
	})
	networkId := idp.NetworkId
	result := &NetworkSsoSignInResult{NetworkId: &networkId, NetworkName: model.GetNetworkNameOf(ctx, networkId)}
	switch {
	case errors.Is(loginErr, model.ErrNetworkSsoLinkRequired) && linkingUserId == nil:
		code, err := networkSsoRandom(settings.FlowSecretByteCount)
		if err != nil {
			return nil, err
		}
		if err := store.PutSignIn(ctx, code, waiting); err != nil {
			return nil, err
		}
		result.LinkRequired, result.LinkCode = true, code
		return result, nil
	case errors.Is(loginErr, model.ErrNetworkSsoLinkRequired):
		// the account is gone since the caller signed in
		return refuseNetworkSsoSignIn(NetworkSsoErrorOwnSignIn, "Sign in to your own URnetwork account first."), nil
	case errors.Is(loginErr, model.ErrNetworkSsoProviderGone):
		return refuseNetworkSsoSignIn(NetworkSsoErrorProviderGone, loginErr.Error()), nil
	case errors.Is(loginErr, model.ErrNetworkSsoOtherAddress):
		return refuseNetworkSsoSignIn(NetworkSsoErrorOtherAddress, loginErr.Error()), nil
	case errors.Is(loginErr, model.ErrIdpIdentityLinkedElsewhere):
		return refuseNetworkSsoSignIn(NetworkSsoErrorOtherAccount, loginErr.Error()), nil
	case loginErr != nil:
		return nil, loginErr
	}
	result.Linked = login.Linked
	if login.Pending {
		result.Pending = true
		return result, nil
	}
	signed, signIn, err := model.MintNetworkSignIn(ctx, login.UserId, idp.NetworkId, session.NetworkSsoSessionKind, true)
	if err != nil {
		return nil, err
	}
	if signIn == nil {
		return refuseNetworkSsoSignIn(NetworkSsoErrorNoAccess, "You have no access to this team."), nil
	}
	result.ByJwt = signed
	return result, nil
}
