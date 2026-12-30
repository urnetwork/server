package model

// §7.6's team IdPs (R-TEAM-4, R-TEAM-8, R-TEAM-12, D-TEAM-4, D-TEAM-23, Q-TEAM-4;
// TEAM-M6-05): OpenID Connect only, one or more network_idp rows a team's Owner
// adds with POST /network/idp, each authenticating only its own network.
//
//	client     the code flow with PKCE S256, state and nonce
//	           (network_sso_controller.go); the IdP authenticates api by
//	           private_key_jwt, or by a client secret that api keeps sealed
//	           under a key only vault holds, never in the clear. Without that
//	           vault key, an IdP asking that way is refused: it fails closed
//	identity   (idp_id, sub), never an email (OIDC Core §5.7): a sub of another
//	           IdP is another identity
//	link       an identity links to an existing user only once that user has
//	           signed in with its own credential in the same flow, at the
//	           redeem of the flow's sign-in code by the app that began it
//	           (D-TEAM-23); an email alone, verified or not, links nothing, so a
//	           password account registered with a team's email before its domain
//	           was verified is never handed to the IdP
//	address    an identity links only with an address of a domain the team
//	           holds verified, so a public IdP's other people begin nothing
//	JIT        a linked user's first sign-in to the team makes it a pending
//	           member (§7.6): unsigned IdP data adds no reader, so it reaches
//	           nothing until an admin invites the IdP-verified email, which
//	           counts as the person's own for that team's invite alone
//	           (network_invite_model.go), the person accepts, and an admin's
//	           device admits theirs
//	reauth     each IdP sign-in moves the member's reauth_deadline 7 days on,
//	           which bounds access after the IdP disables the user where no
//	           SCIM runs
//
// A new IdP owes Owners and Admins the network authority notice (§7.8), and so
// does one taken away (network_idp_remove_model.go).
//
// A sign-in's flow waits between its start and its callback in Redis, under
// {sso_<state>} for FlowTtl, and is taken once (RedisNetworkSsoFlowStore;
// QD-720, §2.8's api-3). What the callback verified waits the same way for the
// app that began the flow (network_sso_sign_in_model.go).
//
// Not here, and listed by TEAM-M6-05's draft: a person with no URnetwork account
// signing in first through an IdP, which needs an account the flow can make;
// and the vault key's provisioning.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// Tunables of team IdPs.
type NetworkIdpSettings struct {
	// How long a member's access lasts after its newest IdP sign-in where no
	// SCIM runs: 7 days (§7.6).
	ReauthWindow time.Duration
	// How long one sign-in flow lives between its start and its callback:
	// 10 min, a sign-in at the IdP with a second factor (QD-720).
	FlowTtl time.Duration
	// How long what a callback verified waits for the app that began the flow:
	// 10 min, in which a person with no URnetwork account makes one. A new code
	// for the same sign-in keeps the first one's end.
	SignInTtl time.Duration
	// The random bytes in each of a flow's state and nonce: 16,
	// which is 128 bits and 22 characters of base64url.
	FlowSecretByteCount int
	// The longest state the flow store looks up, in characters: 64. A
	// callback's state is a caller's text until a flow answers for it.
	FlowStateMaxLength int
	// The widths of network_idp's issuer and client_id columns, in bytes:
	// 1024 each.
	IssuerMaxLength   int
	ClientIdMaxLength int
	// The longest sub an IdP may assert, in bytes: 255 ASCII characters (OIDC
	// Core §2), network_idp_identity's width.
	SubMaxLength int
}

func DefaultNetworkIdpSettings() *NetworkIdpSettings {
	return &NetworkIdpSettings{
		ReauthWindow:        7 * 24 * time.Hour,
		FlowTtl:             10 * time.Minute,
		SignInTtl:           10 * time.Minute,
		FlowSecretByteCount: 16,
		FlowStateMaxLength:  64,
		IssuerMaxLength:     1024,
		ClientIdMaxLength:   1024,
		SubMaxLength:        255,
	}
}

// How an IdP authenticates api at its token endpoint.
const (
	NetworkIdpClientAuthPrivateKeyJwt = "private_key_jwt"
	NetworkIdpClientAuthClientSecret  = "client_secret"
)

// The vault resource holding the 32-byte key that seals IdP client secrets.
// Only vault holds it (§7.6: secrets live only in vault).
const NetworkIdpSecretKeyVaultResource = "network_idp_secret_key"

// An IdP as network_idp holds it, its secret still sealed.
type NetworkIdp struct {
	IdpId      server.Id
	NetworkId  server.Id
	Issuer     string
	ClientId   string
	ClientAuth string
	// the client secret sealed under the vault key, nil for private_key_jwt
	clientSecretCiphertext []byte
}

// The key that seals client secrets, nil while vault holds none. A test
// replaces it.
var networkIdpSecretKey = func() []byte {
	resource, err := server.Vault.SimpleResource(NetworkIdpSecretKeyVaultResource)
	if err != nil {
		return nil
	}
	key, err := resource.BytesE()
	if err != nil || len(key) != 32 {
		return nil
	}
	return key
}

// Replaces the vault key for a test, returning a restore function.
func Testing_SetNetworkIdpSecretKey(key []byte) func() {
	previous := networkIdpSecretKey
	networkIdpSecretKey = func() []byte { return key }
	return func() {
		networkIdpSecretKey = previous
	}
}

// Whether api can sign private_key_jwt client assertions (network_idp_key_model.go):
// a team's keys are sealed under the key that seals client secrets.
var networkIdpPrivateKeyJwtAvailable = func() bool {
	return networkIdpSecretKey() != nil
}

// value sealed under key: a 12-byte nonce, then AES-256-GCM over value, boundTo
// its additional data, so that what was sealed to one row does not open in
// another.
func sealNetworkIdpValue(key []byte, value []byte, boundTo []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, value, boundTo), nil
}

// What sealNetworkIdpValue sealed under key to boundTo.
func openNetworkIdpValue(key []byte, sealed []byte, boundTo []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("a sealed value too short")
	}
	return aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], boundTo)
}

// The client secret sealed under key for idpId.
func sealNetworkIdpSecret(key []byte, idpId server.Id, secret string) ([]byte, error) {
	return sealNetworkIdpValue(key, []byte(secret), idpId.Bytes())
}

// Seals secret for idpId under the current vault key, for a test that writes
// an IdP row itself, such as one whose issuer is a loopback test server.
func Testing_SealNetworkIdpSecret(idpId server.Id, secret string) ([]byte, error) {
	key := networkIdpSecretKey()
	if key == nil {
		return nil, errors.New("vault holds no IdP secret key")
	}
	return sealNetworkIdpSecret(key, idpId, secret)
}

// The IdP's client secret, opened under the vault key.
func (self *NetworkIdp) ClientSecret() (string, error) {
	if self.ClientAuth != NetworkIdpClientAuthClientSecret || len(self.clientSecretCiphertext) == 0 {
		return "", errors.New("the IdP has no client secret")
	}
	key := networkIdpSecretKey()
	if key == nil {
		return "", errors.New("vault holds no IdP secret key")
	}
	secret, err := openNetworkIdpValue(key, self.clientSecretCiphertext, self.IdpId.Bytes())
	if err != nil {
		return "", err
	}
	return string(secret), nil
}

// An issuer api may fetch from: an https URL with no user, query or fragment,
// whose host is a name or a public address. A host that resolves to a private
// address is refused where api dials it (the OIDC client's dialer).
func ValidNetworkIdpIssuer(issuer string) error {
	if issuer == "" || DefaultNetworkIdpSettings().IssuerMaxLength < len(issuer) {
		return errors.New("The issuer is missing or too long.")
	}
	issuerUrl, err := url.Parse(issuer)
	if err != nil || issuerUrl.Scheme != "https" || issuerUrl.Host == "" || issuerUrl.User != nil ||
		issuerUrl.RawQuery != "" || issuerUrl.Fragment != "" {
		return errors.New("The issuer must be an https URL with no query or fragment.")
	}
	if address, err := netip.ParseAddr(strings.Trim(issuerUrl.Hostname(), "[]")); err == nil && !NetworkIdpPublicAddress(address) {
		return errors.New("The issuer's host must be public.")
	}
	return nil
}

// Whether api may dial address for an IdP or an audit webhook
// (PublicInternetAddress).
func NetworkIdpPublicAddress(address netip.Addr) bool {
	return PublicInternetAddress(address)
}

// A dialer's Control that refuses every non-public address, so a name that
// resolves inside api's network is never fetched (NetworkIdpPublicAddress).
func NetworkIdpDialControl(network string, address string, conn interface{}) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !NetworkIdpPublicAddress(ip) {
		return fmt.Errorf("an IdP at a non-public address")
	}
	return nil
}

type CreateNetworkIdpArgs struct {
	Issuer   string `json:"issuer"`
	ClientId string `json:"client_id"`
	// private_key_jwt or client_secret
	ClientAuth string `json:"client_auth"`
	// with client_secret only; sealed at once and never answered back
	ClientSecret string `json:"client_secret,omitempty"`
	// an admin token's command commits to the secret in its place
	// (sidecar.AdminCommandSecret), and sends it beside the body once the person
	// agreed to that
	ClientSecretCommitment string `json:"client_secret_commitment,omitempty"`
	// the secret of an admin token's command, from its header alone
	HeaderSecret string `json:"-"`
}

// Never the secret.
func (self *CreateNetworkIdpArgs) String() string {
	return "CreateNetworkIdpArgs{issuer " + self.Issuer + "}"
}

// As String, for %#v.
func (self *CreateNetworkIdpArgs) GoString() string {
	return self.String()
}

// The client secret the caller gives: the body's, or for an admin token the
// header's, which must be the one the consented command commits to. False for a
// secret given any other way.
func (self *CreateNetworkIdpArgs) secret(adminCommand *session.AdminCommandUse) (string, bool) {
	if adminCommand != nil && self.ClientAuth != NetworkIdpClientAuthClientSecret {
		return "", self.ClientSecret == "" && self.ClientSecretCommitment == ""
	}
	return networkIdpSecretOf(adminCommand, self.ClientSecret, self.ClientSecretCommitment, self.HeaderSecret)
}

// The client secret of a request: its body's, or for an admin token its
// header's, which must be the one the consented command commits to. False for a
// secret given any other way.
func networkIdpSecretOf(adminCommand *session.AdminCommandUse, bodySecret string, commitment string, headerSecret string) (string, bool) {
	if adminCommand == nil {
		return bodySecret, commitment == ""
	}
	sent, err := sidecar.ParseAdminCommandSecret(headerSecret)
	if err != nil {
		return "", false
	}
	defer sent.Erase()
	if bodySecret != "" || !sent.Matches(commitment) {
		return "", false
	}
	return string(sent.Secret()), true
}

type CreateNetworkIdpError struct {
	// a NetworkIdpError* value that an app words itself, or none
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type CreateNetworkIdpResult struct {
	IdpId *server.Id             `json:"idp_id,omitempty"`
	Error *CreateNetworkIdpError `json:"error,omitempty"`
}

// §7.5's team routes check the tier. A test replaces it.
var networkIdpRequireTeamTier = RequireTeamTier

// Replaces the tier check for a test, returning a restore function.
func Testing_SetNetworkIdpRequireTeamTier(requireTeamTier func(ctx context.Context, networkId server.Id) error) func() {
	previous := networkIdpRequireTeamTier
	networkIdpRequireTeamTier = requireTeamTier
	return func() {
		networkIdpRequireTeamTier = previous
	}
}

// The action and target of an IdP's admin event.
const (
	AdminEventActionIdpAdd = "idp.add"
	AdminEventTargetIdp    = "idp"
)

// The refusals of the IdP route.
const (
	networkIdpRefusedMessage = "Only the team's Owners may add its IdPs."
	// an admin token's command never carries a client secret (checkNetworkIdpAdminCommandBody)
	networkIdpAdminCommandSecretMessage = "A command never carries a client secret: its body shows in the authorization URL and on the consent page. It carries client_secret_commitment, and the secret follows once the person agreed."
	// what came is not the secret the command commits to, or came another way
	networkIdpSecretNotAgreedMessage = "The client secret is not the one that was agreed to. Run the command again."
)

func init() {
	// `ur admin idp add` (TEAM-M6-08): a one-command admin token reaches the
	// route, its use spent in the IdP's transaction, and a command carrying a
	// client secret, or none and no commitment to one, is refused before any
	// consent shows it
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/idp", checkNetworkIdpAdminCommandBody)
}

// Refuses an admin command's body that carries a client secret, and one that
// asks for a client_secret IdP without a commitment to its secret: ur-cli's
// authorization request carries the body in the browser's URL, ur prints the URL
// and the consent page shows the body, and a secret never rides there. What
// rides there is the commitment, a hash under a salt ur keeps until the person
// agreed (sidecar.AdminCommandSecret). The body is read as
// the route reads it, so no spelling of the member the route would take as the
// secret passes.
func checkNetworkIdpAdminCommandBody(body []byte) error {
	args := &CreateNetworkIdpArgs{}
	if 0 < len(body) {
		if err := json.Unmarshal(body, args); err != nil {
			return errors.New("The IdP's body does not parse.")
		}
	}
	if args.ClientSecret != "" {
		return errors.New(networkIdpAdminCommandSecretMessage)
	}
	committed := sidecar.IsAdminCommandSecretCommitment(args.ClientSecretCommitment)
	if (args.ClientAuth == NetworkIdpClientAuthClientSecret) != committed || args.ClientSecretCommitment != "" && !committed {
		return errors.New(networkIdpAdminCommandSecretMessage)
	}
	return nil
}

// POST /network/idp (§7.6): adds an OIDC IdP to the caller's team, its secret
// sealed under the vault key. Team only (§7.5's team routes), and the
// Owner's: the route's role gate asks the Owner's permission, and the insert's
// transaction checks it again. A one-command admin token with the all scope
// adds an IdP once (`ur admin idp add`, TEAM-M6-08), its use spent in the
// insert's transaction and a replay answering the first. A client_secret IdP's
// command commits to the secret, which comes in the request's header and is
// taken only where it is that one.
func CreateNetworkIdp(createNetworkIdp *CreateNetworkIdpArgs, clientSession *session.ClientSession) (*CreateNetworkIdpResult, error) {
	refuse := func(message string) (*CreateNetworkIdpResult, error) {
		return &CreateNetworkIdpResult{Error: &CreateNetworkIdpError{Code: networkIdpErrorCodes[message], Message: message}}, nil
	}
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requireAdminCommandTeamScope(clientSession); err != nil {
		return nil, err
	}
	adminCommand := clientSession.AdminCommand
	clientSecret, ok := createNetworkIdp.secret(adminCommand)
	if !ok {
		return refuse(networkIdpSecretNotAgreedMessage)
	}
	networkId := clientSession.ByJwt.NetworkId
	if err := networkIdpRequireTeamTier(clientSession.Ctx, networkId); err != nil {
		return nil, err
	}
	if !NetworkIsTeam(clientSession.Ctx, networkId) {
		return refuse("Only a team network has an IdP.")
	}
	if err := ValidNetworkIdpIssuer(createNetworkIdp.Issuer); err != nil {
		return refuse(err.Error())
	}
	if createNetworkIdp.ClientId == "" || DefaultNetworkIdpSettings().ClientIdMaxLength < len(createNetworkIdp.ClientId) {
		return refuse("The client id is missing or too long.")
	}
	idpId := server.NewId()
	var sealed []byte
	switch createNetworkIdp.ClientAuth {
	case NetworkIdpClientAuthPrivateKeyJwt:
		if clientSecret != "" {
			return refuse("A private_key_jwt IdP takes no client secret.")
		}
		if !networkIdpPrivateKeyJwtAvailable() {
			return refuse(networkIdpKeyUnavailableMessage)
		}
	case NetworkIdpClientAuthClientSecret:
		if clientSecret == "" {
			return refuse("A client_secret IdP needs its secret.")
		}
		key := networkIdpSecretKey()
		if key == nil {
			return refuse("Client secrets are not available yet.")
		}
		var err error
		sealed, err = sealNetworkIdpSecret(key, idpId, clientSecret)
		if err != nil {
			return nil, err
		}
	default:
		return refuse("The client auth is private_key_jwt or client_secret.")
	}
	now := server.NowUtc()
	refused := false
	var answer *CreateNetworkIdpResult
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		refused, answer = false, nil
		if !teamCallerPermitsWithQuery(clientSession.Ctx, tx, clientSession, RolePermissionOwner) {
			refused = true
			return
		}
		if adminCommand != nil {
			replayed := &CreateNetworkIdpResult{}
			replay, err := ReplayAdminTokenUseInTx(clientSession.Ctx, tx, adminCommand, now, replayed)
			server.Raise(err)
			if replay {
				// the first use's answer, and nothing runs
				answer = replayed
				return
			}
		}
		if createNetworkIdp.ClientAuth == NetworkIdpClientAuthPrivateKeyJwt && !networkIdpSignsInTx(clientSession.Ctx, tx, networkId) {
			// nothing changed, so nothing is spent
			answer, _ = refuse(networkIdpKeyNoneMessage)
			return
		}
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth, client_secret_ciphertext)
				VALUES ($1, $2, $3, $4, $5, $6)
			`,
			idpId,
			networkId,
			createNetworkIdp.Issuer,
			createNetworkIdp.ClientId,
			createNetworkIdp.ClientAuth,
			sealed,
		))
		AddAdminEventInTx(clientSession.Ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionIdpAdd, AdminEventTargetIdp, &idpId))
		// a new way to sign people in owes Owners and Admins a notice (§7.8)
		oweSecurityNetworkAuthorityNoticeInTx(clientSession.Ctx, tx, networkId, &SecurityNetworkAuthorityChange{
			ChangeTime: now,
			Action:     SecurityNetworkAuthorityIdp,
			Via:        securityNoticeVia(clientSession.Ctx),
		})
		answer = &CreateNetworkIdpResult{IdpId: &idpId}
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(clientSession.Ctx, tx, adminCommand, answer))
		}
	})
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkIdpRefusedMessage)
	}
	return answer, nil
}

// The IdP, nil for none. A binary that does not link MG6 has none.
func GetNetworkIdp(ctx context.Context, idpId server.Id) (idp *NetworkIdp) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT idp_id, network_id, issuer, client_id, client_auth, client_secret_ciphertext
				FROM network_idp
				WHERE idp_id = $1
			`,
			idpId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				idp = &NetworkIdp{}
				server.Raise(result.Scan(&idp.IdpId, &idp.NetworkId, &idp.Issuer, &idp.ClientId, &idp.ClientAuth, &idp.clientSecretCiphertext))
			}
		})
	})
	return
}

// Refused: the identity is linked to another user already.
var ErrIdpIdentityLinkedElsewhere = errors.New("The IdP identity belongs to another user.")

// The user an IdP identity is linked to, false for none.
func IdpIdentityUserInTx(ctx context.Context, tx server.PgTx, idpId server.Id, sub string) (userId server.Id, ok bool) {
	result, err := tx.Query(
		ctx,
		`SELECT user_id FROM network_idp_identity WHERE idp_id = $1 AND sub = $2`,
		idpId,
		sub,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&userId))
			ok = true
		}
	})
	return
}

// Links the identity (idpId, sub) to userId in tx (D-TEAM-4, D-TEAM-23): an
// identity links once, and a second link to the same user changes nothing. The
// caller has shown that userId signed in with its own credential in this flow;
// nothing here reads an email.
func LinkIdpIdentityInTx(ctx context.Context, tx server.PgTx, idpId server.Id, sub string, userId server.Id) error {
	if subMaxLength := DefaultNetworkIdpSettings().SubMaxLength; sub == "" || subMaxLength < len(sub) {
		return fmt.Errorf("an IdP sub is 1 to %d characters", subMaxLength)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_idp_identity (idp_id, sub, user_id)
			VALUES ($1, $2, $3)
			ON CONFLICT (idp_id, sub) DO NOTHING
		`,
		idpId,
		sub,
		userId,
	))
	linkedUserId, ok := IdpIdentityUserInTx(ctx, tx, idpId, sub)
	if !ok || linkedUserId != userId {
		return ErrIdpIdentityLinkedElsewhere
	}
	return nil
}

// LinkIdpIdentityInTx in its own transaction.
func LinkIdpIdentity(ctx context.Context, idpId server.Id, sub string, userId server.Id) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = LinkIdpIdentityInTx(ctx, tx, idpId, sub, userId)
	})
	return
}

// What an IdP asserts of one sign-in, its ID token verified.
type NetworkOidcIdentity struct {
	Sub           string
	Email         string
	EmailVerified bool
	// the groups that the IdP says the person is in (NetworkOidcGroupsOfClaim),
	// nil where the token doesn't tell
	Groups []string
}

// Refused: the IdP identity is linked to no user, and the flow carried no
// user's own sign-in to link it to (D-TEAM-23).
var ErrNetworkSsoLinkRequired = errors.New("Sign in with your URnetwork account first, then sign in with your team's IdP to link them.")

// Refused: the identity belongs to nobody yet, and the IdP gives it no address in
// a domain the team holds verified.
var ErrNetworkSsoOtherAddress = errors.New("This isn't an account of your team. Use the one your team gave you.")

// Whether the IdP's address for an identity is in a domain that the team holds
// verified. An IdP may hold other people than the team's, a public one above
// all, so an identity of another address begins nothing here.
func networkSsoTeamAddressInTx(ctx context.Context, tx server.PgTx, networkId server.Id, email string) (teamAddress bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_domain
				WHERE network_id = $1 AND domain = $2 AND verify_time IS NOT NULL
			)
		`,
		networkId,
		NetworkSsoDomainOfEmail(email),
	).Scan(&teamAddress))
	return
}

// One IdP sign-in's result.
type NetworkSsoLogin struct {
	NetworkId server.Id
	UserId    server.Id
	MemberId  server.Id
	// the membership awaits an admin's admission (§7.6's JIT)
	Pending bool
	// this sign-in linked the identity
	Linked bool
}

// An IdP sign-in at now (§7.6): the identity's user, linking it to
// linkingUserId when it has none and the flow carried that user's own sign-in;
// that user's membership of the IdP's network, made pending at its first
// sign-in; and its reauth_deadline moved a window on. ErrNetworkSsoLinkRequired
// for an unlinked identity with no linking user, whatever email it asserts, and
// ErrNetworkSsoOtherAddress for one whose address is not the team's, before
// anybody is asked to link it. A linked identity is its sub alone, so a new
// address changes nothing for it. ErrNetworkSsoProviderGone for an IdP the network no
// longer has.
func ResolveNetworkSsoLoginInTx(
	ctx context.Context,
	tx server.PgTx,
	idp *NetworkIdp,
	identity *NetworkOidcIdentity,
	linkingUserId *server.Id,
	now time.Time,
	settings *NetworkIdpSettings,
) (*NetworkSsoLogin, error) {
	if !HoldNetworkIdpInTx(ctx, tx, idp.NetworkId, idp.IdpId) {
		return nil, ErrNetworkSsoProviderGone
	}
	login := &NetworkSsoLogin{NetworkId: idp.NetworkId}
	userId, linked := IdpIdentityUserInTx(ctx, tx, idp.IdpId, identity.Sub)
	if !linked {
		if !networkSsoTeamAddressInTx(ctx, tx, idp.NetworkId, identity.Email) {
			return nil, ErrNetworkSsoOtherAddress
		}
		if linkingUserId == nil {
			return nil, ErrNetworkSsoLinkRequired
		}
		userId = *linkingUserId
	}
	if !lockNetworkJoinInTx(ctx, tx, idp.NetworkId, userId) {
		return nil, ErrNetworkSsoLinkRequired
	}
	login.UserId = userId
	if !linked {
		if err := LinkIdpIdentityInTx(ctx, tx, idp.IdpId, identity.Sub, userId); err != nil {
			return nil, err
		}
		login.Linked = true
	}
	member := GetNetworkMemberOfUserInTx(ctx, tx, idp.NetworkId, login.UserId)
	if member == nil {
		var email *string
		if identity.EmailVerified && identity.Email != "" {
			// the IdP-verified email the admitting device invites (§7.6),
			// recorded for that and never read as an identity
			email = &identity.Email
		}
		var scimUserId *server.Id
		if email != nil {
			// the id the same IdP was answered when it provisioned the person,
			// so that its active=false finds them
			scimUserId = takeNetworkScimUserIdInTx(ctx, tx, idp.NetworkId, login.UserId, strings.TrimSpace(*email), now)
		}
		var waiting bool
		var err error
		member, waiting, err = addJoiningTeamMemberInTx(ctx, tx, &AddNetworkMemberArgs{
			MemberId:  scimUserId,
			NetworkId: idp.NetworkId,
			UserId:    login.UserId,
			Email:     email,
			Role:      NetworkMemberRoleMember,
			Pending:   true,
		}, NetworkMemberRoleMember, now)
		if err != nil {
			return nil, err
		}
		if waiting {
			address := ""
			if email != nil {
				address = *email
			}
			addTeamSeatWaitNoticeInTx(ctx, tx, idp.NetworkId, member.MemberId, address, now)
		}
		// a membership the server made, pending, is an admin action in the
		// team's log (§7.11): by the user that signed in, of its own membership
		actorId, memberId := login.UserId, member.MemberId
		event := &AdminEvent{
			NetworkId:  idp.NetworkId,
			ActorKind:  AdminEventActorUser,
			ActorId:    &actorId,
			Action:     AdminEventActionMemberAdd,
			TargetKind: AdminEventTargetMember,
			TargetId:   &memberId,
			Result:     AdminEventResultOk,
		}
		if requestId, ok := session.RequestIdFromContext(ctx); ok {
			event.RequestId = &requestId
		}
		AddAdminEventInTx(ctx, tx, event)
	} else if identity.EmailVerified && identity.Email != "" {
		// a member by an invitation, maybe to an address the IdP doesn't list:
		// it says here which person of its directory they are
		keepNetworkMemberScimUserIdInTx(ctx, tx, idp.NetworkId, member.MemberId, member.UserId, strings.TrimSpace(identity.Email), now)
	}
	login.MemberId, login.Pending = member.MemberId, member.Pending
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_member SET reauth_deadline = $3 WHERE network_id = $1 AND member_id = $2`,
		idp.NetworkId,
		member.MemberId,
		now.Add(settings.ReauthWindow),
	))
	setSignInNetworkDirectoryGroupsInTx(ctx, tx, idp, member.MemberId, identity.Groups, now)
	return login, nil
}

// One sign-in flow between its start and its callback: what the IdP's answer
// is checked against.
type NetworkSsoFlow struct {
	// the state parameter, 128 random bits, the flow's key
	State     string    `json:"state"`
	IdpId     server.Id `json:"idp_id"`
	NetworkId server.Id `json:"network_id"`
	// the ID token's nonce, 128 random bits
	Nonce string `json:"nonce"`
	// PKCE's code_verifier, whose S256 the authorization request carried
	CodeVerifier string `json:"code_verifier"`
	RedirectUri  string `json:"redirect_uri"`
	// the state of the app that began the flow, which names where its answer
	// returns and comes back with it
	AppState string `json:"app_state"`
	// the S256 challenge of the verifier that app holds, which alone redeems
	// the answer's code
	AppChallenge string    `json:"app_challenge"`
	CreateTime   time.Time `json:"create_time"`
}

// Where flows wait between their start and their callback. Take answers a flow
// once, so a replayed state finds nothing.
type NetworkSsoFlowStore interface {
	Put(ctx context.Context, flow *NetworkSsoFlow, ttl time.Duration) error
	// The flow, removed; nil for none: unknown, expired or taken.
	Take(ctx context.Context, state string) (*NetworkSsoFlow, error)
	// Keeps what a callback verified under its sign-in code, until its
	// ExpireTime.
	PutSignIn(ctx context.Context, code string, signIn *NetworkSsoSignIn) error
	// The sign-in of the code, removed; nil for none, as Take.
	TakeSignIn(ctx context.Context, code string) (*NetworkSsoSignIn, error)
}

// This process's flow store: the Redis one from the start (QD-720), which a
// test replaces. With none, every sign-in flow is refused: it fails closed.
var networkSsoFlowStore atomic.Pointer[NetworkSsoFlowStore]

func init() {
	SetNetworkSsoFlowStore(NewRedisNetworkSsoFlowStore(DefaultNetworkIdpSettings()))
}

// Installs the flow store; nil removes it.
func SetNetworkSsoFlowStore(store NetworkSsoFlowStore) {
	if store == nil {
		networkSsoFlowStore.Store(nil)
		return
	}
	networkSsoFlowStore.Store(&store)
}

// This process's flow store, nil for none.
func CurrentNetworkSsoFlowStore() NetworkSsoFlowStore {
	store := networkSsoFlowStore.Load()
	if store == nil {
		return nil
	}
	return *store
}

// The Redis key a flow waits under, {sso_<state>} (QD-720; §2.8's api-3). The
// key is the whole tag, so a flow is one key in one slot.
func networkSsoFlowKey(state string) string {
	return "{sso_" + state + "}"
}

// Whether state can be a flow's key: 1 to maxLength characters of base64url's
// alphabet, which is what BeginNetworkSso makes. A callback's state is a
// caller's text, and nothing else of it reaches a key.
func validNetworkSsoFlowState(state string, maxLength int) bool {
	if state == "" || maxLength < len(state) {
		return false
	}
	for _, c := range []byte(state) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// A flow as Redis holds it: the flow's JSON with the time the store stops
// answering it, which the key's own ttl enforces too.
type redisNetworkSsoFlow struct {
	NetworkSsoFlow
	ExpireTime time.Time `json:"expire_time"`
}

// The flow store on Redis (QD-720; §2.8's api-3): a flow is the JSON value of
// {sso_<state>}, written once with its ttl and taken with GETDEL, so of any
// number of callbacks carrying one state, on any api instance, at most one is
// answered the flow. The state is soft (§19.7): a lost Redis loses only the
// sign-ins in flight, which start again.
//
// Safe for concurrent use.
type RedisNetworkSsoFlowStore struct {
	settings *NetworkIdpSettings
	now      atomic.Pointer[func() time.Time]
}

func NewRedisNetworkSsoFlowStore(settings *NetworkIdpSettings) *RedisNetworkSsoFlowStore {
	return &RedisNetworkSsoFlowStore{settings: settings}
}

// Replaces the store's clock for a test.
func (self *RedisNetworkSsoFlowStore) Testing_SetNow(now func() time.Time) {
	self.now.Store(&now)
}

func (self *RedisNetworkSsoFlowStore) nowUtc() time.Time {
	if now := self.now.Load(); now != nil {
		return (*now)()
	}
	return server.NowUtc()
}

// Runs one command of a flow, never replayed: a SET or GETDEL whose reply was
// lost may have been applied, and the caller is told so rather than given a
// second run's answer. A raise is returned as its error.
func networkSsoFlowRedis(ctx context.Context, callback func(server.RedisClient) error) (returnErr error) {
	server.HandleError(func() {
		server.RedisDoOnce(ctx, func(r server.RedisClient) {
			returnErr = callback(r)
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// Keeps the flow under its state for ttl. A flow with no usable state, a ttl
// that is not positive, which Redis would read as no expiry, and a state that
// already holds a flow are refused.
func (self *RedisNetworkSsoFlowStore) Put(ctx context.Context, flow *NetworkSsoFlow, ttl time.Duration) error {
	if flow == nil || !validNetworkSsoFlowState(flow.State, self.settings.FlowStateMaxLength) {
		return errors.New("a sign-in flow needs a state")
	}
	if ttl <= 0 {
		return errors.New("a sign-in flow needs a positive ttl")
	}
	flowJson, err := json.Marshal(&redisNetworkSsoFlow{
		NetworkSsoFlow: *flow,
		ExpireTime:     self.nowUtc().Add(ttl),
	})
	if err != nil {
		return err
	}
	stored := false
	err = networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		stored, err = r.SetNX(ctx, networkSsoFlowKey(flow.State), flowJson, ttl).Result()
		return err
	})
	if err != nil {
		return err
	}
	if !stored {
		return errors.New("a sign-in flow's state is already in use")
	}
	return nil
}

// The flow of state, removed by the GETDEL that read it; nil for an unknown,
// taken or expired one. A value that does not read as that state's flow is an
// error, and is gone.
func (self *RedisNetworkSsoFlowStore) Take(ctx context.Context, state string) (*NetworkSsoFlow, error) {
	if !validNetworkSsoFlowState(state, self.settings.FlowStateMaxLength) {
		return nil, nil
	}
	var flowJson []byte
	err := networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		flowJson, err = r.GetDel(ctx, networkSsoFlowKey(state)).Bytes()
		if errors.Is(err, server.RedisNil) {
			flowJson = nil
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if flowJson == nil {
		return nil, nil
	}
	stored := &redisNetworkSsoFlow{}
	if err := json.Unmarshal(flowJson, stored); err != nil {
		// never the parse error, which can quote the value
		return nil, errors.New("a sign-in flow that does not parse")
	}
	if stored.State != state {
		return nil, errors.New("a sign-in flow under another state's key")
	}
	if !self.nowUtc().Before(stored.ExpireTime) {
		// Redis's ttl ends the key; this ends a flow the key outlived
		return nil, nil
	}
	return &stored.NetworkSsoFlow, nil
}
