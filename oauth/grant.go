package oauth

// The grant flows: minting an authorization code once the user has consented,
// and exchanging a code or a refresh token for tokens.
//
// These are the decision points, kept out of the http handlers so they can be
// tested without a request. The handlers translate to and from the wire; the
// rules live here.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
	errUnauthorizedNotApprover  = fmt.Errorf("%w: only the network's Owners and Admins can connect an application", ErrUnauthorizedUser)
)

// The declared reasons, whose words reach the user.
var unauthorizedReasons = []error{
	errUnauthorizedGuestNetwork,
	errUnauthorizedNoNetwork,
	errUnauthorizedSignInAgain,
	errUnauthorizedNotApprover,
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
	// an edge login's alone (edge_login.go's program shares row): the audience
	// a program share host's front asks as ur_audience, members or accounts,
	// which the issuer narrows to the network's setting and never reads for
	// any other origin
	UrAudience string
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
	// rfc 8707 makes resource optional. A client that names none, as most
	// generic oauth clients do not, is asking for the one resource this
	// server issues tokens for.
	if request.Resource == "" {
		request.Resource = DefaultResource
	}
	if _, err := CanonicalResource(request.Resource); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, err)
	}

	client, err := GetClient(ctx, request.ClientId)
	if err != nil {
		return nil, err
	}
	// a client stored under a reserved name before registration refused them,
	// or a cimd document served from the cache, is not shown to a user
	// (client_trust.go)
	if err := checkClientName(client); err != nil {
		return nil, err
	}

	// oauth 2.1 requires pkce of every public client. A confidential client
	// authenticates at the token endpoint instead (client_auth.go); when it
	// sends a challenge, the challenge is checked all the same.
	if request.CodeChallenge == "" {
		if !client.Confidential() {
			return nil, fmt.Errorf("%w: code_challenge is required", ErrInvalidRequest)
		}
		request.CodeChallengeMethod = ""
	} else if request.CodeChallengeMethod != PkceMethodS256 {
		return nil, fmt.Errorf("%w: code_challenge_method must be S256", ErrInvalidRequest)
	} else if !s256CodeChallenge(request.CodeChallenge) {
		// no verifier matches any other challenge (verifyPkce), and the code
		// stores it
		return nil, fmt.Errorf("%w: code_challenge must be an S256 challenge", ErrInvalidRequest)
	}
	// the code stores the nonce, for the id token
	if !storableText(request.Nonce, maxNonceLength) {
		return nil, fmt.Errorf("%w: nonce is too long or holds a character that cannot be stored", ErrInvalidRequest)
	}

	// rfc 6749 3.3: a request without scope gets the default, here the scope
	// the client registered, else the resource's scopes
	if len(FilterSupportedScopes(request.Scopes)) == 0 && len(request.Scopes) == 0 {
		request.Scopes = client.DefaultScopes()
	}

	if request.RedirectUri == "" {
		return nil, fmt.Errorf("%w: redirect_uri is required", ErrInvalidRequest)
	}
	if !client.ValidRedirectUri(request.RedirectUri) {
		return nil, ErrInvalidRedirect
	}

	return client, nil
}

// oauth_authorization_code.nonce
const maxNonceLength = 256

// Reports whether a code challenge is an S256 challenge (rfc 7636 4.2): the
// unpadded base64url of a sha-256, 43 characters.
func s256CodeChallenge(codeChallenge string) bool {
	if len(codeChallenge) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(codeChallenge)
	return err == nil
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
	// The approving sign-in came from the team's own IdP, still there or not,
	// which only a terminal's sign-in reads (urcli_sign_in.go)
	TeamIdp bool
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
		// asked at the route too (api/route_permission.go), where a member removed since would still pass
		if !model.OauthApproverStandsInTx(ctx, tx, user.NetworkId, user.UserId) {
			returnErr = errUnauthorizedNotApprover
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
	// optional (rfc 8707): when given it must be the resource the code was
	// minted for
	Resource string
	// the client proved a secret at the token endpoint (client_auth.go)
	ClientAuthenticated bool
	// the request's client address (ip:port, session.ResolveClientAddress):
	// an exact resend from the same network is answered with the exchange's
	// answer (code_replay.go). Empty when unknown, which nothing matches.
	ClientAddress string
}

// Exchanges an authorization code for tokens. The tokens are issued in the
// transaction that redeems the code, so the code is spent with its grant or
// not at all: an exchange that fails before its commit leaves the code
// redeemable. An exact resend of an exchange whose answer was lost is
// answered with that answer; any other presentation that proves what the
// redeeming exchange proved is a second use of the code, and revokes the
// refresh tokens the code issued (code_replay.go). ur-cli's codes redeem only
// with a DPoP proof, through ExchangeUrcliCode.
func ExchangeCode(ctx context.Context, args *ExchangeCodeArgs) (*TokenResponse, error) {
	if args.ClientId == UrcliClientId {
		return nil, fmt.Errorf("%w: ur-cli's code redeems with a DPoP proof", ErrInvalidRequest)
	}
	resource := ""
	if args.Resource != "" {
		var err error
		resource, err = CanonicalResource(args.Resource)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, err)
		}
	}
	// the redirect uri rules hold at the token step too: no code is exchanged
	// for a redirect uri that no client may use
	if err := checkRedirectUri(args.RedirectUri, ApplicationTypeNative); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, err)
	}

	replay := newCodeReplay(ctx, args)
	var (
		code       *AuthorizationCode
		redemption *codeRedemption
		redeemErr  error
		response   *TokenResponse
		issueErr   error
	)
	server.Tx(ctx, func(tx server.PgTx) {
		// Tx may rerun the callback
		response, issueErr = nil, nil
		code, redemption, redeemErr = redeemAuthorizationCodeInTx(
			ctx,
			tx,
			args.Code,
			args.ClientId,
			args.RedirectUri,
			args.CodeVerifier,
			resource,
			args.ClientAuthenticated,
			func(code *AuthorizationCode) (*server.Id, error) {
				// a removed member's codes go with its membership; this also
				// holds an approver that lost its role since
				if !model.OauthApproverStandsInTx(ctx, tx, code.NetworkId, code.UserId) {
					response, issueErr = nil, fmt.Errorf("%w: the approver may no longer connect an application to the network", ErrInvalidGrant)
					return nil, issueErr
				}
				var refreshFamilyId *server.Id
				response, refreshFamilyId, issueErr = issueTokensInTx(ctx, tx, &issueTokensArgs{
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
				return refreshFamilyId, issueErr
			},
		)
	})
	if issueErr != nil {
		return nil, issueErr
	}
	if redemption != nil {
		// the replay is asked first, so an exact resend is never revoked
		switch replay.find(ctx, redemption) {
		case codeReplayExact:
			return replay.replayedResponse(), nil
		case codeReplayNotExact:
			replay.revoke(ctx, redemption)
		case codeReplayStoreUnread:
			// whether this is the client's exact resend is unknown: refused,
			// revoking nothing, or a store outage would turn every client's
			// resend into a second use of its code
			codeReplayCounter.WithLabelValues("read_failed").Inc()
		}
	}
	if redeemErr != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, redeemErr)
	}

	replay.keep(ctx, code, response)
	return response, nil
}

type RefreshArgs struct {
	RefreshToken string
	ClientId     string
	// optional narrowing, per rfc 6749: a refresh may request a subset of the
	// originally granted scope, never a superset
	Scopes []string
	// the request's client address (ip:port, session.ResolveClientAddress):
	// an exact resend from the same network is answered with the rotation's
	// answer (refresh_replay.go). Empty when unknown, which nothing matches.
	ClientAddress string
}

// Exchanges a refresh token for tokens, rotating the refresh token. The
// rotation's tokens are signed in the transaction that retires the token and
// writes its successor, so a refresh commits with its whole answer or changes
// nothing: one that ends before its commit, because its client hung up or its
// tokens could not be signed, leaves the token usable for the client's retry,
// and one that ends after keeps its answer for the client's resend. An exact
// resend of a refresh whose answer was lost is answered with that answer
// instead of revoking the grant (refresh_replay.go).
func Refresh(ctx context.Context, args *RefreshArgs) (*TokenResponse, error) {
	replay := newRefreshReplay(ctx, args)
	var (
		response *TokenResponse
		issueErr error
	)
	// the narrowing is applied and validated inside the rotation, so a
	// rejected scope does not consume the token
	grant, nextRefreshToken, err := rotateRefreshToken(
		ctx,
		args.RefreshToken,
		args.ClientId,
		args.Scopes,
		func(familyId server.Id, rotateTime time.Time) bool {
			return replay.find(ctx, familyId, rotateTime)
		},
		func(tx server.PgTx, grant *RefreshToken) error {
			response, issueErr = mintTokens(&issueTokensArgs{
				ClientId:  grant.ClientId,
				UserId:    grant.UserId,
				NetworkId: grant.NetworkId,
				Resource:  grant.Resource,
				Scopes:    grant.Scopes,
				Principal: grant.Principal,
				Roles:     grant.Roles,
				AuthTime:  grant.AuthTime,
			}, func() string {
				return networkNameForNetworkInTx(ctx, tx, grant.NetworkId)
			})
			return issueErr
		},
	)
	if errors.Is(err, errRefreshTokenReplayed) {
		return replay.replayedResponse(), nil
	}
	// an issue error ends the rotation's transaction with nothing written,
	// so the transaction never reruns past it
	if err != nil && issueErr != nil {
		return nil, issueErr
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, err)
	}

	response.RefreshToken = nextRefreshToken
	replay.keep(ctx, grant.FamilyId, response)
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

// Issues a grant's tokens in the caller's transaction: an access token, an id
// token when the grant has openid, and with NewRefresh a refresh token in a
// new family when it has offline_access. Returns the family of the refresh
// token it issued, nil for none. An error writes nothing.
func issueTokensInTx(ctx context.Context, tx server.PgTx, args *issueTokensArgs) (*TokenResponse, *server.Id, error) {
	// a scope retired since its grant was approved, mcp:fetch once the Bot
	// launch turns fetch off, is granted no more: it reaches neither the access
	// token nor a new refresh token (mcp_scopes.go)
	live := *args
	live.Scopes = CurrentMcpScopeSettings().LiveScopes(args.Scopes)
	args = &live

	response, err := mintTokens(args, func() string {
		return networkNameForNetworkInTx(ctx, tx, args.NetworkId)
	})
	if err != nil {
		return nil, nil, err
	}

	// last, so an error before it writes nothing
	var refreshFamilyId *server.Id
	if args.NewRefresh && HasScope(args.Scopes, ScopeOfflineAccess) {
		refreshToken := args.refreshToken()
		refreshTokenStr, err := createRefreshTokenInTx(ctx, tx, refreshToken)
		if err != nil {
			return nil, nil, err
		}
		response.RefreshToken = refreshTokenStr
		refreshFamilyId = &refreshToken.FamilyId
	}

	return response, refreshFamilyId, nil
}

// The refresh token a grant's tokens include, before its family is made.
func (self *issueTokensArgs) refreshToken() *RefreshToken {
	return &RefreshToken{
		ClientId:  self.ClientId,
		UserId:    self.UserId,
		NetworkId: self.NetworkId,
		Resource:  self.Resource,
		Scopes:    self.Scopes,
		Principal: self.Principal,
		Roles:     self.Roles,
		AuthTime:  self.AuthTime,
	}
}

// Signs a grant's access token, and its id token when the grant has openid.
// networkName reads the name of the grant's network, for the id token.
func mintTokens(args *issueTokensArgs, networkName func() string) (*TokenResponse, error) {
	// a retired scope reaches no token (mcp_scopes.go)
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
		idToken, err := MintIdToken(&MintIdTokenArgs{
			UserId:      args.UserId,
			NetworkId:   args.NetworkId,
			NetworkName: networkName(),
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

// As networkNameForNetwork, in the caller's transaction.
func networkNameForNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) string {
	networkName := ""

	result, err := tx.Query(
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

	return networkName
}
