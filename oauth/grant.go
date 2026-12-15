package oauth

// The grant flows: minting an authorization code once the user has consented,
// and exchanging a code or a refresh token for tokens.
//
// These are the decision points, kept out of the http handlers so they can be
// tested without a request. The handlers translate to and from the wire; the
// rules live here.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

var (
	ErrInvalidRequest   = errors.New("invalid_request")
	ErrInvalidGrant     = errors.New("invalid_grant")
	ErrUnauthorizedUser = errors.New("unauthorized")
	ErrConsentRequired  = errors.New("consent_required")
)

// The reasons a user may not authorize, which tell the user what to do.
var (
	errUnauthorizedGuestNetwork = fmt.Errorf("%w: upgrade the guest network before authorizing", ErrUnauthorizedUser)
	errUnauthorizedNoNetwork    = fmt.Errorf("%w: no network", ErrUnauthorizedUser)
	errUnauthorizedSignInAgain  = fmt.Errorf("%w: sign in again before authorizing", ErrUnauthorizedUser)
)

// The declared reasons, whose words reach the user.
var unauthorizedReasons = []error{
	errUnauthorizedGuestNetwork,
	errUnauthorizedNoNetwork,
	errUnauthorizedSignInAgain,
}

// What the authorization endpoint received from the client.
type AuthorizationRequest struct {
	ClientId            string
	RedirectUri         string
	ResponseType        string
	Scopes              []string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	Nonce               string
	// RFC 9449 §10's binding of the code to a DPoP key: ur-cli's alone
	DpopJkt string
	// RFC 9396's authorization_details: ur-cli's one command and its consent
	// code (urcli.go)
	AuthorizationDetails string
	// an edge login's alone (edge_sign_in.go): an invited endpoint's invite
	// hashes, which its front sends as ur_invite, repeated
	UrInvites []string
	// an edge login's alone (edge_login.go's community row): the visitors-pay
	// mode its front states as ur_visitor_pays, ask or required, "" for off
	// (QD-1712), which the issuer takes only for an endpoint no grant answers,
	// a local network's, and never reads where a grant answers
	UrVisitorPays string
	// an edge login's alone: the visitor's answer to accept_charge on the
	// consent page, true to accept and false to decline; nil where the page
	// states none, which keeps what the visitor's remembered sign-in consented
	// to
	AcceptCharge *bool
}

// Validates an authorization request before any user interaction, so a
// malformed or hostile request is refused before a consent screen is shown.
//
// A request that fails here must NOT be redirected back to the client:
// the redirect uri is only trustworthy once it has been matched against the
// registered set, so errors found here are shown to the user instead.
func ValidateAuthorizationRequest(
	ctx context.Context,
	request *AuthorizationRequest,
) (*Client, error) {
	if request.ClientId == "" {
		return nil, fmt.Errorf("%w: client_id is required", ErrInvalidRequest)
	}
	if request.ResponseType != "code" {
		return nil, fmt.Errorf("%w: only the code response_type is supported", ErrInvalidRequest)
	}
	// oauth 2.1 requires pkce for every client
	if request.CodeChallenge == "" {
		return nil, fmt.Errorf("%w: code_challenge is required", ErrInvalidRequest)
	}
	if request.CodeChallengeMethod != PkceMethodS256 {
		return nil, fmt.Errorf("%w: code_challenge_method must be S256", ErrInvalidRequest)
	}
	if request.Resource == "" {
		return nil, fmt.Errorf("%w: resource is required", ErrInvalidRequest)
	}
	if _, err := CanonicalResource(request.Resource); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, err)
	}

	client, err := GetClient(ctx, request.ClientId)
	if err != nil {
		return nil, err
	}

	if request.RedirectUri == "" {
		return nil, fmt.Errorf("%w: redirect_uri is required", ErrInvalidRequest)
	}
	if !client.ValidRedirectUri(request.RedirectUri) {
		return nil, ErrInvalidRedirect
	}

	return client, nil
}

// The authenticated user approving a request.
type AuthorizingUser struct {
	edgeCredential *session.ByJwt
	UserId         server.Id
	NetworkId      server.Id
	NetworkName    string
	GuestMode      bool
	Principal      string
	Roles          []string
	AuthTime       time.Time
	// When the approving sign-in's credential was created
	// (session.ByJwt.CreateTime). A credential rotation after it (a password
	// reset, a sign-out-all) retires the sign-in, so the approval is refused.
	CredentialTime time.Time
	// The client whose credential approves, which an edge login's token names
	// (ur_client_id); nil for a person's own sign-in, which holds none.
	ClientId *server.Id
	// The address the approving request came from, which only an edge login's
	// charge grant reads, for its /64 or /32 (charge_grant.go). Never stored or
	// logged.
	ClientAddr netip.Addr
}

// Mints an authorization code for a consented request. The caller has already
// authenticated the user and shown consent when required.
//
// The consent and the code are written in one transaction that holds the
// network's session lifecycle lock shared. A credential rotation holds it
// exclusively while it revokes the user's grants (RevokeUserGrantsInTx), so an
// approval either commits before the rotation and is revoked by it, or waits
// for it and is refused because the approving credential is older than the
// rotation.
func Authorize(
	ctx context.Context,
	request *AuthorizationRequest,
	user *AuthorizingUser,
) (string, error) {
	// ur-cli authorizes one command only through its own consent (urcli.go)
	if request.ClientId == UrcliClientId {
		return "", ErrUrcliConsentRequired
	}
	// an edge origin signs in the visitors its audience admits (edge_login.go)
	if origin, isOrigin, err := resolveEdgeOrigin(ctx, request.ClientId); isOrigin || err != nil {
		if err != nil {
			return "", err
		}
		return authorizeEdgeVisitor(ctx, origin, request, user)
	}

	return authorizeRegisteredClient(ctx, request, user)
}

func authorizeRegisteredClient(ctx context.Context, request *AuthorizationRequest, user *AuthorizingUser) (string, error) {
	client, err := ValidateAuthorizationRequest(ctx, request)
	if err != nil {
		return "", err
	}

	// a guest network cannot be billed, and every scope that matters bills
	if user.GuestMode {
		return "", errUnauthorizedGuestNetwork
	}
	if user.NetworkId == (server.Id{}) {
		return "", errUnauthorizedNoNetwork
	}

	scopes := FilterSupportedScopes(request.Scopes)
	if len(scopes) == 0 {
		return "", fmt.Errorf("%w: no supported scope requested", ErrInvalidRequest)
	}

	resource, err := CanonicalResource(request.Resource)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrInvalidRequest, err)
	}

	authTime := user.AuthTime
	if authTime.IsZero() {
		authTime = server.NowUtc()
	}

	consent := &Consent{
		UserId:    user.UserId,
		ClientId:  client.ClientId,
		NetworkId: user.NetworkId,
		Scopes:    scopes,
	}
	code := &AuthorizationCode{
		ClientId:            client.ClientId,
		UserId:              user.UserId,
		NetworkId:           user.NetworkId,
		RedirectUri:         request.RedirectUri,
		CodeChallenge:       request.CodeChallenge,
		CodeChallengeMethod: request.CodeChallengeMethod,
		Resource:            resource,
		Scopes:              scopes,
		Nonce:               request.Nonce,
		Principal:           user.Principal,
		Roles:               user.Roles,
		AuthTime:            authTime,
	}
	codeStr, err := newAuthorizationCode(code)
	if err != nil {
		return "", err
	}

	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		// Tx may rerun the callback
		returnErr = nil

		server.Raise(session.LockSessionLifecycle(ctx, tx, user.NetworkId, false))
		// read after the lock, so a rotation that committed while this waited
		// is seen
		if !credentialCurrentInTx(ctx, tx, user.UserId, user.CredentialTime) {
			returnErr = errUnauthorizedSignInAgain
			return
		}

		// consent is recorded here rather than at the consent screen, so a
		// screen that is shown but abandoned grants nothing
		saveConsentInTx(ctx, tx, consent)
		insertAuthorizationCodeInTx(ctx, tx, codeStr, code)
	}, server.TxReadCommitted)
	if returnErr != nil {
		return "", returnErr
	}

	return codeStr, nil
}

// The token endpoint response.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IdToken      string `json:"id_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type ExchangeCodeArgs struct {
	Code         string
	ClientId     string
	RedirectUri  string
	CodeVerifier string
	Resource     string
}

// Exchanges an authorization code for tokens. ur-cli's codes redeem only with
// a DPoP proof, through ExchangeUrcliCode.
func ExchangeCode(ctx context.Context, args *ExchangeCodeArgs) (*TokenResponse, error) {
	if args.ClientId == UrcliClientId {
		return nil, fmt.Errorf("%w: ur-cli's code redeems with a DPoP proof", ErrInvalidRequest)
	}
	resource, err := CanonicalResource(args.Resource)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, err)
	}
	// the redirect uri rules hold at the token step too: no code is exchanged
	// for a redirect uri that no client may use
	if err := checkRedirectUri(args.RedirectUri, ApplicationTypeNative); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, err)
	}

	code, err := RedeemAuthorizationCode(
		ctx,
		args.Code,
		args.ClientId,
		args.RedirectUri,
		args.CodeVerifier,
		resource,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, err)
	}

	return issueTokens(ctx, &issueTokensArgs{
		ClientId:   code.ClientId,
		UserId:     code.UserId,
		NetworkId:  code.NetworkId,
		Resource:   code.Resource,
		Scopes:     code.Scopes,
		Principal:  code.Principal,
		Roles:      code.Roles,
		AuthTime:   code.AuthTime,
		Nonce:      code.Nonce,
		NewRefresh: true,
	})
}

type RefreshArgs struct {
	RefreshToken string
	ClientId     string
	// optional narrowing, per rfc 6749: a refresh may request a subset of the
	// originally granted scope, never a superset
	Scopes []string
}

// Exchanges a refresh token for tokens, rotating the refresh token.
func Refresh(ctx context.Context, args *RefreshArgs) (*TokenResponse, error) {
	// the narrowing is applied and validated inside the rotation, so a
	// rejected scope does not consume the token
	grant, nextRefreshToken, err := RotateRefreshToken(
		ctx,
		args.RefreshToken,
		args.ClientId,
		args.Scopes,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, err)
	}

	response, err := issueTokens(ctx, &issueTokensArgs{
		ClientId:  grant.ClientId,
		UserId:    grant.UserId,
		NetworkId: grant.NetworkId,
		Resource:  grant.Resource,
		Scopes:    grant.Scopes,
		Principal: grant.Principal,
		Roles:     grant.Roles,
		AuthTime:  grant.AuthTime,
	})
	if err != nil {
		return nil, err
	}

	response.RefreshToken = nextRefreshToken
	return response, nil
}

type issueTokensArgs struct {
	ClientId   string
	UserId     server.Id
	NetworkId  server.Id
	Resource   string
	Scopes     []string
	Principal  string
	Roles      []string
	AuthTime   time.Time
	Nonce      string
	NewRefresh bool
}

func issueTokens(ctx context.Context, args *issueTokensArgs) (*TokenResponse, error) {
	// a scope retired since its grant was approved, mcp:fetch once the Bot
	// launch turns fetch off, is granted no more: it reaches neither the access
	// token nor a new refresh token (mcp_scopes.go)
	scopes := CurrentMcpScopeSettings().LiveScopes(args.Scopes)

	accessToken, expiry, err := MintAccessToken(&MintAccessTokenArgs{
		UserId:    args.UserId,
		NetworkId: args.NetworkId,
		ClientId:  args.ClientId,
		Audience:  args.Resource,
		Scopes:    scopes,
		Principal: args.Principal,
		Roles:     args.Roles,
	})
	if err != nil {
		return nil, err
	}

	response := &TokenResponse{
		AccessToken: accessToken,
		TokenType:   "Bearer",
		ExpiresIn:   int(time.Until(expiry).Seconds()),
		Scope:       FormatScope(scopes),
	}

	if HasScope(scopes, ScopeOpenid) {
		networkName := networkNameForNetwork(ctx, args.NetworkId)
		idToken, err := MintIdToken(&MintIdTokenArgs{
			UserId:      args.UserId,
			NetworkId:   args.NetworkId,
			NetworkName: networkName,
			ClientId:    args.ClientId,
			Nonce:       args.Nonce,
			AuthTime:    args.AuthTime,
			AccessToken: accessToken,
		})
		if err != nil {
			return nil, err
		}
		response.IdToken = idToken
	}

	if args.NewRefresh && HasScope(scopes, ScopeOfflineAccess) {
		refreshToken, err := CreateRefreshToken(ctx, &RefreshToken{
			ClientId:  args.ClientId,
			UserId:    args.UserId,
			NetworkId: args.NetworkId,
			Resource:  args.Resource,
			Scopes:    scopes,
			Principal: args.Principal,
			Roles:     args.Roles,
			AuthTime:  args.AuthTime,
		})
		if err != nil {
			return nil, err
		}
		response.RefreshToken = refreshToken
	}

	return response, nil
}

// The openid connect userinfo claims.
type UserInfo struct {
	Sub         string `json:"sub"`
	NetworkId   string `json:"network_id,omitempty"`
	NetworkName string `json:"network_name,omitempty"`
	Principal   string `json:"principal,omitempty"`
}

func networkNameForNetwork(ctx context.Context, networkId server.Id) string {
	networkName := ""

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_name
			FROM network
			WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkName))
			}
		})
	})

	return networkName
}
