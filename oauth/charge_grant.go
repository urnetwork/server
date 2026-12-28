package oauth

// Visitors paying at the TLS edge (§7.8's charge row, §13.7's visitors-pay row and charge binds; owner decisions 812
// and 813; tls-signin-charge-api): the issuer's TlsChargeGrant, and the two routes of Account › Connected apps.
//
//	consent   POST /oauth/authorize with accept_charge signs a grant in sidecar's format (sidecar/tls_charge_grant.go)
//	          under the chg- key set. It names the visitor, the endpoint, the visitor's /64 or /32 as the request's
//	          address gives it, and the endpoint's visitor_pays. Its id is the one the visitor already holds
//	          active at the endpoint, else a new one
//	refused   no grant can be issued with no chg- key, with no address to read, or in a binary that does not link MG5.
//	          accept_charge is then refused with accept_charge_unavailable, and the consent page says so
//	          (ConsentResult.AcceptChargeUnavailable). Under ask the visitor still signs in without it, and the site
//	          pays. Under required no one signs in
//	team      a team pays at other networks' sites until it turns that off (model's network_team_charges_model.go;
//	          owner decision 1145). While it is off, accept_charge there is refused with team_charges_off and the page
//	          says so (ConsentResult.TeamChargesOff). Under ask the site pays, and under required no one signs in. A
//	          consent given before the last turning off writes no grant, even where the team pays again by then
//	sealed    until its code is redeemed, the grant waits in oauth_authorization_code.charge_grant_seal, encrypted
//	          under a key made from the code itself. api keeps only the code's hash, so the stored bytes hold no
//	          address anyone can read, api included (I-13)
//	redeemed  the redemption clears the seal and opens it, checks the grant under the issuer's own chg- keys, and
//	          writes its row (model.IssueTlsChargeGrant), and only then answers it as charge_grant. A grant that fails
//	          a check is dropped: the sign-in goes on without it, and remembers no accept_charge
//	listed    GET /oauth/charge-grants: the sites the caller signed in to, each with its grant and this month's bytes
//	revoked   POST /oauth/charge-grant-revoke: one grant by its id, or a site by its origin (model.RevokeTlsChargeGrants)
//	ended     POST /oauth/endpoint-charges-end: the endpoint's own network ends every visitor's grant at one of its
//	          endpoints, at a BR5 visitors-pay Off cutover (model.EndTlsEndpointChargeGrants; the owner's answer to
//	          tls-signin-br5-off-cutover-authority, QD-1868). It is refused 409 while the endpoint asks visitors to
//	          pay, so it moves no cost to the network before the change that decides it (endpointChargesEndRefusal)
//
// The first two routes answer a person about its own sign-ins alone, under its own network credential: an API key and
// an unsigned identity present no person, as they mint no edge login (edgeAuthorizingUser). The third answers the
// network that published the endpoint, under its network credential, never a client's: the publishing device's person
// calls it once the Off re-file is current, and calling it again is always safe. api's copy of the network's state can
// be behind that device's, so the call waits for its caller to repeat it. Nothing here logs a token, a grant, an email,
// a hash or an address (I-7, I-13).

import (
	"context"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// No charge grant can be issued now, so accept_charge is refused: the consent page names this
// (accept_charge_unavailable).
var ErrEdgeAcceptChargeUnavailable = errors.New("no charge grant can be issued")

// The seal's format: a version byte, XChaCha20's nonce and the ciphertext, the version byte being the additional data.
// The key is HKDF-SHA256 of the code under this label.
const (
	chargeGrantSealVersion = 1
	chargeGrantSealInfo    = "urnetwork-sidecar-v1/tls-charge-grant-seal"
)

// The same endpoint with nothing to pay, as a sign-in that cannot take accept_charge reads it.
func (self *EdgeEndpoint) withoutCharge() *EdgeEndpoint {
	endpoint := *self
	endpoint.VisitorPays = 0
	return &endpoint
}

// Whether a charge grant can be issued to the user: the row can be written, a chg- key signs, and the request's address
// gives a prefix.
func edgeChargeAvailable(user *AuthorizingUser) bool {
	if !server.SidecarMg5Linked() || len(signerKeysOf(SignerKeySetCharge)) == 0 || user == nil {
		return false
	}
	_, ok := sidecar.TlsChargeGrantPrefix(user.ClientAddr)
	return ok
}

// The grant a visitor consents to now, signed. ErrEdgeAcceptChargeUnavailable where none can be.
func mintEdgeChargeGrantInTx(ctx context.Context, tx server.PgTx, origin *EdgeOrigin, endpoint *EdgeEndpoint, visitor *edgeVisitor, user *AuthorizingUser, now time.Time) (string, error) {
	if !edgeChargeAvailable(user) {
		return "", ErrEdgeAcceptChargeUnavailable
	}
	prefix, _ := sidecar.TlsChargeGrantPrefix(user.ClientAddr)
	host := origin.Name()
	grantId, found := model.GetStandingTlsChargeGrantIdInTx(ctx, tx, visitor.userId, visitor.networkId, origin.NetworkId, host, origin.Port, now)
	if !found {
		grantId = server.NewId()
	}
	claims := &sidecar.TlsChargeGrantClaims{
		Issuer:            Issuer(),
		GrantId:           sidecar.Id(grantId),
		UserId:            sidecar.Id(visitor.userId),
		NetworkId:         sidecar.Id(visitor.networkId),
		EndpointNetworkId: sidecar.Id(origin.NetworkId),
		Host:              host,
		Port:              origin.Port,
		Prefix:            prefix,
		VisitorPays:       endpoint.visitorPaysText(),
		IssuedAt:          now.Unix(),
		ExpireAt:          now.Add(currentEdgeLoginSettings().ChargeGrantLifetime).Unix(),
	}
	if visitor.clientId != nil {
		clientId := sidecar.Id(*visitor.clientId)
		claims.ClientId = &clientId
	}
	return signEdgeChargeGrant(claims)
}

// The claims as a token under the chg- set's signing key. ErrEdgeAcceptChargeUnavailable where none can be.
func signEdgeChargeGrant(claims *sidecar.TlsChargeGrantClaims) (string, error) {
	signingKey, err := SigningKeyOf(SignerKeySetCharge)
	if err != nil {
		return "", ErrEdgeAcceptChargeUnavailable
	}
	chargeGrant, err := sidecar.SignTlsChargeGrant(claims, signingKey.Kid, chargeGrantPair(signingKey), nil)
	if err != nil {
		// the format's refusal names the claim it refused, never its value
		glog.Warningf("[oauth]edge charge grant not signed: %s\n", err)
		return "", ErrEdgeAcceptChargeUnavailable
	}
	return chargeGrant, nil
}

// A pair key as sidecar's grant format signs with it.
func chargeGrantPair(key *SignerKey) *sidecar.TokenPairPrivateKey {
	return &sidecar.TokenPairPrivateKey{Rsa: key.RsaKey, MlDsa: key.MlDsaKey}
}

// The issuer's own chg- public keys, as every verifier of a grant holds them.
func edgeChargeGrantKeys() (*sidecar.TlsChargeGrantKeys, error) {
	kidKeys := map[string]*sidecar.TokenPairPublicKey{}
	for _, key := range signerKeysOf(SignerKeySetCharge) {
		kidKeys[key.Kid] = chargeGrantPair(key).Public()
	}
	return sidecar.NewTlsChargeGrantKeys(Issuer(), kidKeys)
}

// The cipher of one code's seal.
func chargeGrantSealAead(codeStr string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(codeStr), nil, chargeGrantSealInfo, chacha20poly1305.KeySize)
	if err != nil {
		return nil, err
	}
	return chacha20poly1305.NewX(key)
}

// Seals a signed grant under its code, which alone opens it.
func sealChargeGrant(codeStr string, chargeGrant string) ([]byte, error) {
	aead, err := chargeGrantSealAead(codeStr)
	if err != nil {
		return nil, err
	}
	seal := make([]byte, 1+aead.NonceSize(), 1+aead.NonceSize()+len(chargeGrant)+aead.Overhead())
	seal[0] = chargeGrantSealVersion
	if _, err := rand.Read(seal[1:]); err != nil {
		return nil, err
	}
	return aead.Seal(seal, seal[1:], []byte(chargeGrant), seal[:1]), nil
}

// The grant a seal holds, given its code; false for a seal this code did not make.
func openChargeGrant(codeStr string, seal []byte) (string, bool) {
	aead, err := chargeGrantSealAead(codeStr)
	if err != nil || len(seal) < 1+aead.NonceSize() || seal[0] != chargeGrantSealVersion {
		return "", false
	}
	chargeGrant, err := aead.Open(nil, seal[1:1+aead.NonceSize()], seal[1+aead.NonceSize():], seal[:1])
	if err != nil {
		return "", false
	}
	return string(chargeGrant), true
}

// Writes the grant in the transaction remembering the sign-in. A later revocation prevents the sign-in from
// updating remembered consent. A refused grant logs its reason without identifying the visitor or the grant.
func issueEdgeChargeGrantInTx(ctx context.Context, tx server.PgTx, origin *EdgeOrigin, endpoint *EdgeEndpoint, visitor *edgeVisitor, code *AuthorizationCode, now time.Time) (chargeGrant string, consentRevoked bool) {
	dropped := func(why string) string {
		glog.Infof("[oauth]edge charge grant dropped: %s\n", why)
		return ""
	}
	if code.ChargeGrant == "" {
		return dropped("the code's seal does not open"), false
	}
	if !endpoint.asksCharge() {
		return dropped("the endpoint asks no charge any more"), false
	}
	keys, err := edgeChargeGrantKeys()
	if err != nil {
		return dropped("no chg- key"), false
	}
	claims, err := sidecar.VerifyTlsChargeGrant(code.ChargeGrant, keys, now, nil)
	if err != nil {
		return dropped("its key is gone or its time is past"), false
	}
	if claims.VisitorPays != endpoint.visitorPaysText() {
		return dropped("the endpoint's charge mode changed"), false
	}
	if server.Id(claims.UserId) != visitor.userId ||
		server.Id(claims.NetworkId) != visitor.networkId ||
		server.Id(claims.EndpointNetworkId) != origin.NetworkId ||
		claims.Host != origin.Name() ||
		claims.Port != origin.Port {
		return dropped("it names another visitor or endpoint"), false
	}
	grantId, issued := model.IssueTlsChargeGrantInTx(ctx, tx, &model.TlsChargeGrant{
		GrantId:           server.Id(claims.GrantId),
		VisitorUserId:     visitor.userId,
		VisitorNetworkId:  visitor.networkId,
		VisitorClientId:   visitor.clientId,
		EndpointNetworkId: origin.NetworkId,
		Host:              claims.Host,
		Port:              claims.Port,
		VisitorPays:       claims.VisitorPays,
		RenewTime:         now,
		ExpireTime:        claims.ExpireTime(),
	}, code.CreateTime)
	if !issued {
		return dropped("the visitor revoked it"), true
	}
	if grantId == server.Id(claims.GrantId) {
		return code.ChargeGrant, false
	}
	// The selected grant changed during redemption. Sign the claim for the id that was recorded.
	claims.GrantId = sidecar.Id(grantId)
	chargeGrant, err = signEdgeChargeGrant(claims)
	if err != nil {
		return dropped("no chg- key"), false
	}
	return chargeGrant, false
}

// GET /oauth/charge-grants: the sites the caller signed in to with URnetwork, the newest sign-in first, then any site
// with an active grant and no remembered sign-in in this network.
type GetChargeGrantsResult struct {
	Sites []*ChargeGrantSite `json:"sites"`
}

// One site, as Connected apps shows it.
type ChargeGrantSite struct {
	// the site's origin, its host and its port
	Origin string `json:"origin"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	// absent for a site with a grant and no remembered sign-in
	FirstSignInTime *time.Time `json:"first_sign_in_time,omitempty"`
	LastSignInTime  *time.Time `json:"last_sign_in_time,omitempty"`
	// the client that signed in, absent where the sign-in held none (tls-signin-plan-client-claim)
	ClientId *server.Id `json:"client_id,omitempty"`
	// whether the next sign-in renews a charge without asking
	AcceptCharge bool `json:"accept_charge"`
	// the site's newest charge grant, the active one where there is one; absent for a site never paid for
	Charge *ChargeGrantSiteCharge `json:"charge,omitempty"`
}

// One site's charge grant.
type ChargeGrantSiteCharge struct {
	GrantId server.Id `json:"grant_id"`
	// ask or required, as the site stood at the last sign-in
	VisitorPays string     `json:"visitor_pays"`
	IssueTime   time.Time  `json:"issue_time"`
	RenewTime   time.Time  `json:"renew_time"`
	ExpireTime  time.Time  `json:"expire_time"`
	Revoked     bool       `json:"revoked"`
	RevokeTime  *time.Time `json:"revoke_time,omitempty"`
	// the first day of this month, in UTC, and the bytes the caller's network paid for on this site since
	MonthStart     string `json:"month_start"`
	MonthByteCount int64  `json:"month_byte_count"`
}

// POST /oauth/charge-grant-revoke: one grant, or a site by its origin; exactly one of the two.
type RevokeChargeGrantArgs struct {
	GrantId *server.Id `json:"grant_id,omitempty"`
	Origin  string     `json:"origin,omitempty"`
}

type RevokeChargeGrantResult struct {
	// the grants that were still live, each revoked at the edge by now
	GrantIds []server.Id `json:"grant_ids"`
	// by origin: whether the site was one the caller had signed in to, forgotten now
	Forgotten bool              `json:"forgotten"`
	Error     *ChargeGrantError `json:"error,omitempty"`
}

type ChargeGrantError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

const (
	// the caller holds no grant of that id
	chargeGrantUnknownError = "unknown_grant"

	chargeGrantUnknownMessage     = "No such charge grant."
	chargeGrantCallerMessage      = "Sign in to see the sites you signed in to."
	chargeGrantRevokeMessage      = "Name one grant_id or one origin."
	chargeGrantOriginMessage      = "The origin is not a site's."
	chargeGrantUnmarkedMessage    = "The charge is not stopped yet. Please try again."
	chargeGrantUnavailableMessage = "Charge grants are not available."
)

// The person the two routes answer, by its own network credential: never a client's, an API key's or an unsigned
// identity's.
func chargeGrantCaller(clientSession *session.ClientSession) (userId server.Id, networkId server.Id, err error) {
	user := edgeAuthorizingUser(clientSession)
	if user == nil {
		return server.Id{}, server.Id{}, fmt.Errorf("%d %s", http.StatusForbidden, chargeGrantCallerMessage)
	}
	if !server.SidecarMg5Linked() {
		return server.Id{}, server.Id{}, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnavailableMessage)
	}
	return user.UserId, user.NetworkId, nil
}

// The host and port of a site's origin as its client_id writes it, 443 bare; false for any other text.
func chargeGrantOriginEndpoint(origin string) (host string, port int, ok bool) {
	host, portText, isOrigin := edgeOriginHostPort(origin)
	if !isOrigin {
		return "", 0, false
	}
	if origin == "https://"+host {
		return host, 443, true
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || 65535 < port || model.TlsChargeGrantOrigin(host, port) != origin {
		return "", 0, false
	}
	return host, port, true
}

// GET /oauth/charge-grants (see the file header).
func GetChargeGrants(clientSession *session.ClientSession) (*GetChargeGrantsResult, error) {
	userId, networkId, err := chargeGrantCaller(clientSession)
	if err != nil {
		return nil, err
	}
	return chargeGrantSites(clientSession.Ctx, userId, networkId, server.NowUtc()), nil
}

func chargeGrantSites(ctx context.Context, userId server.Id, networkId server.Id, now time.Time) *GetChargeGrantsResult {
	// each origin's grants, the active first and then the newest renewal
	originGrants := map[string][]*model.TlsChargeGrant{}
	grants := model.ListTlsChargeGrants(ctx, userId, networkId, now)
	for _, grant := range grants {
		origin := model.TlsChargeGrantOrigin(grant.Host, grant.Port)
		originGrants[origin] = append(originGrants[origin], grant)
	}
	chargeOf := func(origin string) *ChargeGrantSiteCharge {
		siteGrants := originGrants[origin]
		if len(siteGrants) == 0 {
			return nil
		}
		newest := siteGrants[0]
		charge := &ChargeGrantSiteCharge{
			GrantId:     newest.GrantId,
			VisitorPays: newest.VisitorPays,
			IssueTime:   newest.IssueTime.UTC(),
			RenewTime:   newest.RenewTime.UTC(),
			ExpireTime:  newest.ExpireTime.UTC(),
			MonthStart:  newest.MonthStart.Format(time.DateOnly),
		}
		if newest.RevokeTime != nil {
			revokeTime := newest.RevokeTime.UTC()
			charge.Revoked = true
			charge.RevokeTime = &revokeTime
		}
		// the name's bytes this month (§7.8), a grant revoked within it among them
		for _, grant := range siteGrants {
			charge.MonthByteCount += grant.MonthByteCount
		}
		return charge
	}
	result := &GetChargeGrantsResult{Sites: []*ChargeGrantSite{}}
	listed := map[string]bool{}
	for _, signIn := range model.ListTlsSignIns(ctx, userId, networkId) {
		host, port, ok := chargeGrantOriginEndpoint(signIn.Origin)
		if !ok {
			continue
		}
		listed[signIn.Origin] = true
		firstTime, lastTime := signIn.FirstTime.UTC(), signIn.LastTime.UTC()
		result.Sites = append(result.Sites, &ChargeGrantSite{
			Origin:          signIn.Origin,
			Host:            host,
			Port:            port,
			FirstSignInTime: &firstTime,
			LastSignInTime:  &lastTime,
			ClientId:        signIn.ClientId,
			AcceptCharge:    signIn.AcceptCharge,
			Charge:          chargeOf(signIn.Origin),
		})
	}
	// a grant that can still charge is always listed: the visitor has since signed in there under another network
	for _, grant := range grants {
		origin := model.TlsChargeGrantOrigin(grant.Host, grant.Port)
		if listed[origin] || !grant.Active(now) {
			continue
		}
		listed[origin] = true
		result.Sites = append(result.Sites, &ChargeGrantSite{
			Origin:   origin,
			Host:     grant.Host,
			Port:     grant.Port,
			ClientId: grant.VisitorClientId,
			Charge:   chargeOf(origin),
		})
	}
	return result
}

// POST /oauth/endpoint-charges-end: one endpoint of the caller's network, the host its visitors' SNI names and the
// port.
type EndEndpointChargesArgs struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type EndEndpointChargesResult struct {
	// the endpoint's grants not past their expiry, each stopped at the edge by now
	GrantIds []server.Id `json:"grant_ids"`
}

// The messages of POST /oauth/endpoint-charges-end's refusals.
const (
	endpointChargesCallerMessage   = "Ending an endpoint's charges takes the network's own credential."
	endpointChargesEndpointMessage = "The host and port are not an endpoint's."
	endpointChargesAskedMessage    = "The site still asks visitors to pay. Turn that off first."
	endpointChargesUnreadMessage   = "The site's settings could not be read. Please try again."
	endpointChargesLocalMessage    = "Ask an Owner, an Admin or a Billing admin to end these charges."
)

// Why the caller may not end the charges at its network's endpoint at host on port now, as a status and a message, nil
// where it may. Every member may call the route, and an end moves the visitors' bytes to the network's own balance, so
// the endpoint's published terms decide it: 409 while they ask visitors to pay, 503 where they cannot be read. A name
// that publishes nothing asks nothing. api holds no terms of an endpoint whose log is in a local store
// (EdgeEndpoint.Local), so there it is a decision of those who set what a team pays, and of a personal network's owner.
func endpointChargesEndRefusal(clientSession *session.ClientSession, host string, port int) error {
	ctx := clientSession.Ctx
	refusal := func(status int, message string) error {
		return fmt.Errorf("%d %s", status, message)
	}
	source := currentEdgeLoginSource()
	if source == nil {
		return refusal(http.StatusServiceUnavailable, endpointChargesUnreadMessage)
	}
	networkId, publishedHost, under, err := source.ResolveOrigin(ctx, host)
	if err != nil && !errors.Is(err, ErrEdgeOriginRefused) {
		glog.Warningf("[oauth]endpoint charges end: the name was not read: %s\n", err)
		return refusal(http.StatusServiceUnavailable, endpointChargesUnreadMessage)
	}
	if !under || networkId != clientSession.ByJwt.NetworkId {
		// no name of the caller's network now, so nothing there asks a visitor to pay it
		return nil
	}
	endpoint, err := source.EdgeEndpoint(ctx, networkId, publishedHost, port, server.NowUtc())
	switch {
	case err != nil:
		glog.Warningf("[oauth]endpoint charges end: the endpoint was not read: %s\n", err)
		return refusal(http.StatusServiceUnavailable, endpointChargesUnreadMessage)
	case endpoint == nil:
		return nil
	case endpoint.Local:
		if !maySetTeamCharges(clientSession) {
			return refusal(http.StatusForbidden, endpointChargesLocalMessage)
		}
		return nil
	case endpoint.asksCharge():
		return refusal(http.StatusConflict, endpointChargesAskedMessage)
	}
	return nil
}

// Whether the caller sets what its network pays: a personal network's owner, and in a team a person signed in whose role
// or rights hold RolePermissionTeamCharges. The user's membership decides which of the two it is, not the credential, which may
// be from before the network became a team.
func maySetTeamCharges(clientSession *session.ClientSession) bool {
	signIn := model.ResolveNetworkSignIn(clientSession.Ctx, clientSession.ByJwt.UserId, clientSession.ByJwt.NetworkId, server.NowUtc())
	switch {
	case signIn == nil:
		return false
	case signIn.MemberId == nil:
		return true
	}
	return edgeAuthorizingUser(clientSession) != nil && signIn.Access().Permits(model.RolePermissionTeamCharges)
}

// POST /oauth/endpoint-charges-end (see the file header): every grant at the caller's network's endpoint is revoked,
// each with its mark set before the answer, and each visitor's remembered sign-in is left as it is. 403 for a client
// token, 400 for a host or port no origin takes, 409 while the endpoint asks visitors to pay, 503 where its terms cannot
// be read, until every mark is set or without MG5.
func EndEndpointCharges(args *EndEndpointChargesArgs, clientSession *session.ClientSession) (*EndEndpointChargesResult, error) {
	if clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId != nil || clientSession.UnsignedIdentity {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, endpointChargesCallerMessage)
	}
	if !server.SidecarMg5Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnavailableMessage)
	}
	if args.Port < 1 || 65535 < args.Port {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, endpointChargesEndpointMessage)
	}
	host, port, ok := chargeGrantOriginEndpoint(model.TlsChargeGrantOrigin(args.Host, args.Port))
	if !ok || host != args.Host || port != args.Port {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, endpointChargesEndpointMessage)
	}
	if err := endpointChargesEndRefusal(clientSession, host, port); err != nil {
		return nil, err
	}
	ended, err := model.EndTlsEndpointChargeGrants(clientSession.Ctx, &model.EndTlsEndpointChargeGrantsArgs{
		EndpointNetworkId: clientSession.ByJwt.NetworkId,
		Host:              host,
		Port:              port,
	})
	switch {
	case errors.Is(err, model.ErrTlsChargeGrantUnmarked):
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnmarkedMessage)
	case err != nil:
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnavailableMessage)
	}
	return &EndEndpointChargesResult{GrantIds: ended.GrantIds}, nil
}

// POST /oauth/charge-grant-revoke (see the file header).
func RevokeChargeGrant(args *RevokeChargeGrantArgs, clientSession *session.ClientSession) (*RevokeChargeGrantResult, error) {
	userId, networkId, err := chargeGrantCaller(clientSession)
	if err != nil {
		return nil, err
	}
	revokeArgs := &model.RevokeTlsChargeGrantsArgs{
		VisitorUserId:    userId,
		VisitorNetworkId: networkId,
		GrantId:          args.GrantId,
	}
	if (args.GrantId == nil) == (args.Origin == "") {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, chargeGrantRevokeMessage)
	}
	if args.Origin != "" {
		host, port, ok := chargeGrantOriginEndpoint(args.Origin)
		if !ok {
			return nil, fmt.Errorf("%d %s", http.StatusBadRequest, chargeGrantOriginMessage)
		}
		revokeArgs.Host, revokeArgs.Port, revokeArgs.Origin = host, port, args.Origin
		revokeArgs.RedirectUri = args.Origin + EdgeCallbackPath
	}
	revoked, err := model.RevokeTlsChargeGrants(clientSession.Ctx, revokeArgs)
	switch {
	case errors.Is(err, model.ErrTlsChargeGrantUnknown):
		return &RevokeChargeGrantResult{
			GrantIds: []server.Id{},
			Error:    &ChargeGrantError{Code: chargeGrantUnknownError, Message: chargeGrantUnknownMessage},
		}, nil
	case errors.Is(err, model.ErrTlsChargeGrantUnmarked):
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnmarkedMessage)
	case err != nil:
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, chargeGrantUnavailableMessage)
	}
	return &RevokeChargeGrantResult{GrantIds: revoked.GrantIds, Forgotten: revoked.Forgotten}, nil
}
