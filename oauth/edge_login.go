package oauth

// §7.8's edge login (R-TEAM-14, D-TEAM-15, I-13; owner decision 811): a
// published name's own front (§13.7's sign-in audiences) signs its visitors in
// through this issuer, which makes the issuer an authority for those origins
// (§2.8 EX8).
//
//	client     the origin itself, client_id=https://<host>.<net>.<root>, with
//	           :<port> for tlsedge's 8443, 8883 and 5671 and 443 written bare,
//	           never :443 (QD-723), a client of no registration and no metadata
//	           document: accepted only while the network <net> names holds, in
//	           its newest verified projection, an active publish grant of
//	           tls/<port>/<host> whose audience signs visitors in (members,
//	           members-device, accounts or invited; §8), and refused once the
//	           grant ends, at authorization and again at the code's redemption.
//	           Each port's endpoint is an origin and a client of its own
//	           (D-TEAM-15), so a grant, a code and a token of one port count for
//	           nothing on another
//	community  a network whose log is in a local store, Community's
//	           (model.NetworkLogLocal, a downgrade's grace included), has no
//	           projection or grant at api, so its origin is accepted while
//	           <host> is one of the network's names, here and at the
//	           redemption, whatever any projection holds (CommunityEdgeEndpoint;
//	           D-TLS-16, D-TEAM-38, owner decision 816). The front holds the
//	           grant's terms itself: the endpoint's visitor_pays is what its
//	           request states as ur_visitor_pays, ask or required and off where
//	           it states none (§13.7's visitors-pay row; QD-1712), which the
//	           code carries to redemption alongside its local authority. Its
//	           audience is members. Its ID token carries the membership, with
//	           no network_name claim for the accounts or invited audiences.
//	program    a member's program share host (edge_login_programs.go), whose
//	shares     shares each have an audience of their own: the front asks for
//	           the audience of the share a visitor opens as ur_audience,
//	           members or accounts, and the sign-in takes the narrower of it
//	           and the network's programs.share, members where it asks none.
//	           The code carries the audience the visitor was admitted under,
//	           the redemption holds it to the setting then, and the ID token
//	           names it as ur_audience, which the front compares with the
//	           share's. The issuer is never told which share it is. A request
//	           for any other origin that states ur_audience changes nothing
//	redirect   exactly that origin's /.well-known/ur/callback, so no open
//	           redirect: no other uri, port, path or query
//	visitor    signed in on ur.io (a team IdP where a team requires one, with
//	           TEAM-M6-05), by the endpoint's audience: under members (and
//	           members-device, whose device step is the front's) only an active
//	           member of the network, in a personal network its owner's own
//	           sign-in, in a Team the current membership of the signed-in
//	           visitor; under accounts any URnetwork account but a guest or a
//	           lag guest; under invited such an account one of whose verified
//	           emails the front's invite list names (edge_sign_in.go)
//	consent    none under members, whose network's own name asks its own
//	           members to sign in; under accounts and invited, and wherever the
//	           grant's visitor_pays asks accept_charge, the consent page asks the
//	           first time and again when the sign-in asks more, a remembered
//	           sign-in (network_tls_sign_in, tls-5) answering the rest
//	token      the code redeems, with its PKCE verifier, for an ID token, and for
//	           the charge grant its consent took, if any (charge_grant.go):
//	           {iss, aud = origin, its port as written, nonce, exp = 60 s
//	           (EdgeLoginSettings.IdTokenDuration), network_id, network_name,
//	           sub}, signed by the id- key set, whose public keys EdgeJwksUri
//	           serves apart from the mcp set's. Under members sub is the
//	           member_id (the owner's user_id in a personal network), network_id
//	           the origin's network, and ur_user_id the member's user; under
//	           accounts and invited sub is the visitor's user_id, network_id the
//	           visitor's own network, and ur_client_id the client that signed
//	           in, omitted where the sign-in holds none
//	           (tls-signin-plan-client-claim)
//	log        each login goes to api's 7-day service log alone (api-11): the
//	           audience, the subject, the network, the client, origin, time and
//	           nonce, never an email, a hash or a name
//
// The issuer reads no projection itself: EdgeLoginSource answers which network
// an origin's host names and the endpoint its port's grant publishes, or, for a
// local network, its names alone. The API installs that source with its
// verified §8.9 gate cache. With none installed every edge origin is refused,
// never fetched as a client metadata document.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	// the path an edge origin's front receives its code at (§7.8)
	EdgeCallbackPath = "/.well-known/ur/callback"
	// the client type of an edge origin
	ClientTypeEdge = "edge"
	// the one scope an edge login asks
	EdgeScopeOpenid = "openid"
	// https's own port, which an origin never writes (QD-723)
	edgeOriginBarePort = "443"
	// the code's scope entries that carry what the visitor consented to, as
	// urcli.go's carry its command: the audience it signed in under, where
	// that is accounts or invited, and its accept_charge. Neither reaches a
	// token, and oauth_authorization_code needs no column for them.
	edgeAudienceScopePrefix = "edge_audience:"
	edgeAcceptChargeScope   = "edge_accept_charge"
	// Only a local endpoint's code carries this scope. Its value is the
	// front's visitor_pays, empty for off.
	edgeVisitorPaysScopePrefix = "edge_visitor_pays:"
)

// Tunables of edge login.
type EdgeLoginSettings struct {
	// How long an edge login's ID token lives: §7.8's 60 s, which a front
	// takes no further than its own IdTokenMaxLifetime.
	IdTokenDuration time.Duration
	// The most ur_invite values an invited sign-in may carry: the format's
	// limit, sidecar.AclTlsBlockSettings.InviteMaxCount's default (64), which
	// the front's invite list holds to (tls-signin-plan-invite-identity). A
	// request with more is refused. Non-positive admits none.
	InviteMaxCount int
	// How long a charge grant lives from its consent, renewed at each sign-in:
	// §7.8's 30 days, the format's own bound
	// (sidecar.TlsChargeGrantSettings.MaxLifetime, the one default), past which
	// no grant is signed.
	ChargeGrantLifetime time.Duration
}

func DefaultEdgeLoginSettings() *EdgeLoginSettings {
	return &EdgeLoginSettings{
		IdTokenDuration:     60 * time.Second,
		InviteMaxCount:      sidecar.DefaultAclTlsBlockSettings().InviteMaxCount,
		ChargeGrantLifetime: sidecar.DefaultTlsChargeGrantSettings().MaxLifetime,
	}
}

var edgeLoginSettings atomic.Pointer[EdgeLoginSettings]

// Installs the issuer's edge login settings; nil restores the defaults.
func SetEdgeLoginSettings(settings *EdgeLoginSettings) {
	edgeLoginSettings.Store(settings)
}

func currentEdgeLoginSettings() *EdgeLoginSettings {
	if settings := edgeLoginSettings.Load(); settings != nil {
		return settings
	}
	return DefaultEdgeLoginSettings()
}

var (
	// the origin is no edge origin this issuer serves, or its grant is not
	// live or signs no visitor in
	ErrEdgeOriginRefused = fmt.Errorf("%w: the origin holds no publish grant that signs visitors in", ErrUnknownClient)
	// the visitor is not one the origin's audience admits
	ErrEdgeVisitorRefused = fmt.Errorf("%w: not a visitor the origin's audience admits", ErrUnauthorizedUser)
	// an invited endpoint's invite list names none of the visitor's verified
	// emails: the consent page names this refusal (not_invited)
	ErrEdgeVisitorNotInvited = fmt.Errorf("%w: not invited to the origin", ErrUnauthorizedUser)
	// the endpoint's visitor_pays is required and the visitor did not accept
	// the charge: the consent page names this condition
	// (accept_charge_required)
	ErrEdgeAcceptChargeRequired = fmt.Errorf("%w: the origin requires accept_charge", ErrUnauthorizedUser)
	// the visitor's team doesn't pay at other networks' sites (owner decision
	// 1145), and the endpoint requires it or the visitor accepted to; the
	// consent page names this (team_charges_off)
	ErrEdgeTeamChargesOff = fmt.Errorf("%w: the visitor's team pays at no other network's site", ErrUnauthorizedUser)
)

// What edge login asks of the projection. Safe for concurrent use.
type EdgeLoginSource interface {
	// The network an edge origin's host names and the published host under it,
	// <host> of <host>.<net>.<root> for a root this server serves; ok false for
	// a host under no such root, which is then no edge origin. ErrEdgeOriginRefused is a name no one signs in at; the
	// network and host stand beside it where one still holds the name, a retiring alias.
	ResolveOrigin(ctx context.Context, originHost string) (networkId server.Id, host string, ok bool, err error)
	// The endpoint the network's newest verified projection publishes, now,
	// at host on port, tls/<port>/<host>, where its grant's audience signs
	// visitors in: AclEdgeEndpointGrant over the network's AclState. nil for
	// none, a grant of the host's other ports answering nothing for this one.
	// For a network whose log is in a local store, Community's, of which api
	// holds no projection, the endpoint its names alone give, whatever a
	// projection holds: CommunityEdgeEndpoint, marked Local (D-TLS-16). A
	// read that cannot tell whether the network is local is an error, never
	// a reading. A system publish's built-in audience, which no grant names
	// (§13.9), is a source's to answer too (TLS-SIGNIN.md section 8's seam).
	EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error)
}

// An endpoint that signs visitors in, as its publish grant reads (§13.7; owner
// decisions 811 to 813), or as a local network's names alone give it.
type EdgeEndpoint struct {
	// members, members-device, accounts or invited
	Audience protocol.AclAudience
	// off, ask or required; unspecified reads as off
	VisitorPays protocol.AclVisitorPays
	// whether some route of the endpoint's table is optional or public
	OpenRoutes bool
	// The network's names alone answered the endpoint, no grant: its log is
	// in a local store, Community's (CommunityEdgeEndpoint; D-TLS-16), and
	// the front holds its terms. Its visitor_pays is then the one the front's
	// request states (withStatement), which an endpoint a grant answers never
	// takes.
	Local bool
	// A program share host's (edge_login_programs.go): Audience is the widest
	// the network's setting allows, and a sign-in takes the narrower of it and
	// what its front's request asks (withAudience).
	ProgramShare bool
}

// The sign-in classes the consent page names (ConsentResult.EdgeAudience).
const (
	// the network's own members: members and members-device alike, whose
	// device step is the front's
	EdgeAudienceMembers = "members"
	// any URnetwork account
	EdgeAudienceAccounts = "accounts"
	// the accounts the endpoint's invite list names
	EdgeAudienceInvited = "invited"
)

// The endpoint's sign-in class, members for an audience this build signs no
// one in under, which AclEdgeEndpointGrant never answers.
func (self *EdgeEndpoint) audienceClass() string {
	switch self.Audience {
	case protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS:
		return EdgeAudienceAccounts
	case protocol.AclAudience_ACL_AUDIENCE_INVITED:
		return EdgeAudienceInvited
	default:
		return EdgeAudienceMembers
	}
}

// Whether the sign-in asks accept_charge (§7.8's charge row): visitor_pays
// ask or required.
func (self *EdgeEndpoint) asksCharge() bool {
	switch self.VisitorPays {
	case protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED:
		return true
	default:
		return false
	}
}

// Whether the sign-in is refused without accept_charge: visitor_pays
// required, a condition of entry.
func (self *EdgeEndpoint) requiresCharge() bool {
	return self.VisitorPays == protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED
}

// Whether the consent page asks the visitor at all: under accounts and
// invited, the visitor's account goes to a site of another network's, and
// wherever the sign-in asks accept_charge, the visitor's balance may pay.
func (self *EdgeEndpoint) consentApplies() bool {
	return self.audienceClass() != EdgeAudienceMembers || self.asksCharge()
}

// visitor_pays as the consent page reads it: ask, required, or "" for off.
func (self *EdgeEndpoint) visitorPaysText() string {
	switch self.VisitorPays {
	case protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK:
		return "ask"
	case protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED:
		return "required"
	default:
		return ""
	}
}

// The visitors-pay mode a front's request states as ur_visitor_pays
// (QD-1712): ask or required, the words the front writes
// (sidecar.TlsChargeVisitorPaysAsk, TlsChargeVisitorPaysRequired), and off
// where it states none; false for any other word, off spelled out among
// them, which the front's grammar leaves out.
func edgeStatedVisitorPays(stated string) (protocol.AclVisitorPays, bool) {
	switch stated {
	case "":
		return protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, true
	case sidecar.TlsChargeVisitorPaysAsk:
		return protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK, true
	case sidecar.TlsChargeVisitorPaysRequired:
		return protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED, true
	default:
		return protocol.AclVisitorPays_ACL_VISITOR_PAYS_UNSPECIFIED, false
	}
}

// The endpoint as a sign-in reads it, given the visitor_pays the front's
// request states (ur_visitor_pays) or its code carried: a Local endpoint,
// which no grant answered, takes it on the front's word (§13.7's visitors-pay
// row; D-TLS-16), and a word outside the front's grammar is a malformed
// request; an endpoint a grant answered keeps the grant's and reads nothing of
// the statement, so a Pro or Team front's statement loosens nothing. A program
// page asks no visitor to pay, whatever its front's request says.
func (self *EdgeEndpoint) withStatement(stated string) (*EdgeEndpoint, error) {
	if !self.Local || self.ProgramShare {
		return self, nil
	}
	visitorPays, ok := edgeStatedVisitorPays(stated)
	if !ok {
		return nil, fmt.Errorf("%w: ur_visitor_pays is ask or required", ErrInvalidRequest)
	}
	endpoint := *self
	endpoint.VisitorPays = visitorPays
	return &endpoint, nil
}

// The endpoint as a sign-in reads it, given the audience the front's request
// asks (ur_audience) or its code was minted under: a program share host's
// takes accounts only where both that and the network's setting say so, and
// members for anything else, a request that asks none among them. Any other
// endpoint's audience is its grant's or its local network's alone, and the
// request's word is not read.
func (self *EdgeEndpoint) withAudience(asked string) *EdgeEndpoint {
	if !self.ProgramShare || asked == EdgeAudienceAccounts {
		return self
	}
	endpoint := *self
	endpoint.Audience = protocol.AclAudience_ACL_AUDIENCE_MEMBERS
	return &endpoint
}

var edgeLoginSource atomic.Pointer[EdgeLoginSource]

// Installs api's source; nil removes it, refusing every edge origin.
func SetEdgeLoginSource(source EdgeLoginSource) {
	if source == nil {
		edgeLoginSource.Store(nil)
		return
	}
	edgeLoginSource.Store(&source)
}

func currentEdgeLoginSource() EdgeLoginSource {
	if source := edgeLoginSource.Load(); source != nil {
		return *source
	}
	return nil
}

// An edge origin as a client_id names it.
type EdgeOrigin struct {
	// https://<host>.<net>.<root>, with :<port> unless the port is 443: the
	// client_id and the ID token's aud
	Origin    string
	NetworkId server.Id
	// the published host the grant names
	Host string
	// the tlsedge port its endpoint listens on: 443, 8443, 8883 or 5671
	Port int
}

// The origin's callback, the one redirect_uri it may use.
func (self *EdgeOrigin) RedirectUri() string {
	return self.Origin + EdgeCallbackPath
}

// The origin's host as a visitor's SNI names it, <host>.<net>.<root> with no
// port: the endpoint's name on the consent page.
func (self *EdgeOrigin) Name() string {
	host, _ := edgeOriginHost(self.Origin)
	return host
}

// The origin as a client's name: its host, with :<port> where it writes one.
func (self *EdgeOrigin) clientName() string {
	return strings.TrimPrefix(self.Origin, "https://")
}

// The host of an https origin with nothing but a lowercase host and, at most,
// a port; false for any other url, which is then no edge origin. Which ports an
// edge origin may write is resolveEdgeOrigin's to say.
func edgeOriginHost(clientId string) (string, bool) {
	host, _, ok := edgeOriginHostPort(clientId)
	return host, ok
}

// edgeOriginHost with the port as the client id writes it, "" for an origin
// that writes none.
func edgeOriginHostPort(clientId string) (host string, portText string, ok bool) {
	originUrl, err := url.Parse(clientId)
	if err != nil || originUrl.Scheme != "https" || originUrl.Host == "" ||
		originUrl.User != nil || originUrl.Path != "" || originUrl.RawQuery != "" || originUrl.Fragment != "" {
		return "", "", false
	}
	host = originUrl.Hostname()
	if host == "" || host != strings.ToLower(host) {
		return "", "", false
	}
	if "https://"+host == clientId {
		return host, "", true
	}
	portText, written := strings.CutPrefix(clientId, "https://"+host+":")
	if !written {
		return "", "", false
	}
	return host, portText, true
}

// The tlsedge port an origin under a served root names, by what it writes
// after its host: none is 443, and a written port is 8443, 8883 or 5671 in its
// one spelling. 443 written out, any other port and any other spelling are
// refused, so each endpoint has one origin and one client_id (QD-723). The four
// ports are the tls/ namespace's own (sidecar.ParseSocketName), which keeps
// the issuer's list the one a listener registers under.
func edgeOriginPort(host string, portText string, written bool) (int, bool) {
	switch {
	case !written:
		portText = edgeOriginBarePort
	case portText == edgeOriginBarePort:
		return 0, false
	}
	socketName := "tls/" + portText + "/" + host
	name, namespace, err := sidecar.ParseSocketName(socketName)
	if err != nil || namespace != sidecar.SocketNamespaceTls || name != socketName {
		return 0, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return 0, false
	}
	return port, true
}

// The edge origin clientId names, ok false for a client id that is no edge
// origin of a root this server serves. An origin under such a root that no
// installed source can judge, or whose port is not one an edge origin writes,
// is refused, not passed on.
func resolveEdgeOrigin(ctx context.Context, clientId string) (origin *EdgeOrigin, ok bool, err error) {
	originHost, portText, isOrigin := edgeOriginHostPort(clientId)
	if !isOrigin {
		return nil, false, nil
	}
	source := currentEdgeLoginSource()
	if source == nil {
		root, err := edgeLoginRoot(ctx, originHost)
		if err != nil || root != "" {
			return nil, true, ErrEdgeOriginRefused
		}
		return nil, false, nil
	}
	networkId, host, under, err := source.ResolveOrigin(ctx, originHost)
	if err != nil {
		return nil, true, fmt.Errorf("%w: %w", ErrEdgeOriginRefused, err)
	}
	if !under {
		return nil, false, nil
	}
	port, served := edgeOriginPort(host, portText, clientId != "https://"+originHost)
	if !served {
		return nil, true, ErrEdgeOriginRefused
	}
	return &EdgeOrigin{Origin: clientId, NetworkId: networkId, Host: host, Port: port}, true, nil
}

// The endpoint the origin's host publishes on its port now, refusing when no
// grant that signs visitors in is live or none can be told.
func edgeOriginEndpoint(ctx context.Context, origin *EdgeOrigin, now time.Time) (*EdgeEndpoint, error) {
	source := currentEdgeLoginSource()
	if source == nil {
		return nil, ErrEdgeOriginRefused
	}
	endpoint, err := source.EdgeEndpoint(ctx, origin.NetworkId, origin.Host, origin.Port, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEdgeOriginRefused, err)
	}
	if endpoint == nil {
		return nil, ErrEdgeOriginRefused
	}
	return endpoint, nil
}

// The client an edge origin is while its grant is live: its one redirect uri,
// openid alone, no registration and nothing fetched.
func edgeOriginClient(ctx context.Context, origin *EdgeOrigin) (*Client, error) {
	if _, err := edgeOriginEndpoint(ctx, origin, server.NowUtc()); err != nil {
		return nil, err
	}
	return &Client{
		ClientId:        origin.Origin,
		ClientType:      ClientTypeEdge,
		ClientName:      origin.clientName(),
		ClientUri:       origin.Origin,
		ApplicationType: ApplicationTypeWeb,
		RedirectUris:    []string{origin.RedirectUri()},
		Scopes:          []string{EdgeScopeOpenid},
	}, nil
}

// The resource-less OIDC request is distinct from every third-party or command grant.
func isEdgeSignIn(request *AuthorizationRequest) bool {
	_, isOrigin := edgeOriginHost(request.ClientId)
	return isOrigin && request.Resource == "" && request.ResponseType == "code" &&
		request.RedirectUri == request.ClientId+EdgeCallbackPath && request.CodeChallengeMethod == PkceMethodS256 &&
		request.CodeChallenge != "" && request.Nonce != "" && slices.Equal(request.Scopes, []string{EdgeScopeOpenid})
}

// IsEdgeSignInRequest lets the role middleware admit a person who lacks key-management
// permission to the edge handler, whatever the person's role. The handler authenticates the
// visitor, verifies the origin and its grant and checks what the endpoint's audience admits:
// destination membership, an account, or an invite. No other grant accepts this request.
func IsEdgeSignInRequest(r *http.Request) bool {
	if r.Body == nil {
		return false
	}
	limit := DefaultOauthHandlerSettings().ConsentRequestMaxByteCount
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || int64(len(body)) > limit {
		return false
	}
	var request ConsentRequest
	return json.Unmarshal(body, &request) == nil && isEdgeSignIn(request.authorizationRequest())
}

// The visitor an edge login signs in, as the endpoint's audience reads it.
type edgeVisitor struct {
	// members, accounts or invited
	audience string
	// the person whose sign-in the consent page holds
	userId server.Id
	// the token's sub: the membership's id under members (the owner's user in
	// a personal network), the user's otherwise
	subjectId server.Id
	// the token's network_id: the origin's under members, the visitor's own
	// otherwise
	networkId   server.Id
	networkName string
	// the client that signed in, nil where the sign-in holds none
	clientId *server.Id
}

// A personal sign-in is portable to a Team with an active membership for its user.
// A personal origin still requires its owner's own network. A Team requiring its IdP
// accepts only a session established there through that IdP.
func edgeMemberSignIn(ctx context.Context, networkId server.Id, user *AuthorizingUser) (*model.NetworkSignIn, error) {
	if user == nil || user.GuestMode || user.NetworkId == (server.Id{}) || user.UserId == (server.Id{}) {
		return nil, ErrEdgeVisitorRefused
	}
	signIn := model.ResolveNetworkSignIn(ctx, user.UserId, networkId, server.NowUtc())
	if signIn == nil || (signIn.MemberId == nil && user.NetworkId != networkId) {
		return nil, ErrEdgeVisitorRefused
	}
	if err := refuseEdgeTeamSignIn(ctx, networkId, user, signIn); err != nil {
		return nil, err
	}
	return signIn, nil
}

// Refuses a visitor whose sign-in a Team's rule does not take at an origin of
// networkId: signIn's Team takes its IdP's sign-ins alone, made in that Team;
// and a sign-in that a Team's IdP gave serves the origins of that Team alone,
// since an IdP answers for its people nowhere else (session/team_sign_in.go).
func refuseEdgeTeamSignIn(ctx context.Context, networkId server.Id, user *AuthorizingUser, signIn *model.NetworkSignIn) error {
	if user.NetworkId != networkId {
		if given, err := user.edgeCredential.GivenByTeamIdp(ctx); err != nil {
			return err
		} else if given {
			return ErrEdgeVisitorRefused
		}
	}
	if signIn.SsoRequired {
		viaIdp, err := user.edgeCredential.AuthenticatedWithTeamIdp(ctx)
		if err != nil {
			return err
		}
		if !viaIdp || user.NetworkId != signIn.NetworkId {
			return ErrEdgeVisitorRefused
		}
	}
	return nil
}

// The visitor the endpoint's audience admits, with the endpoint: the origin's
// grant live, or a local network's names alone with the visitor_pays its
// front's request states, a program share host's under the audience its
// front's request asks, its callback exact, PKCE S256, a nonce and scope
// openid.
func validateEdgeSignIn(ctx context.Context, origin *EdgeOrigin, request *AuthorizationRequest, user *AuthorizingUser) (*EdgeEndpoint, *edgeVisitor, error) {
	if request.RedirectUri != origin.RedirectUri() {
		return nil, nil, ErrInvalidRedirect
	}
	if !isEdgeSignIn(request) {
		return nil, nil, fmt.Errorf("%w: an edge login asks openid with PKCE S256 and a nonce", ErrInvalidRequest)
	}
	endpoint, err := edgeOriginEndpoint(ctx, origin, server.NowUtc())
	if err != nil {
		return nil, nil, err
	}
	endpoint, err = endpoint.withStatement(request.UrVisitorPays)
	if err != nil {
		return nil, nil, err
	}
	endpoint = endpoint.withAudience(request.UrAudience)
	switch endpoint.audienceClass() {
	case EdgeAudienceAccounts:
		visitor, err := edgeAccountSignIn(ctx, origin.NetworkId, user, EdgeAudienceAccounts)
		if err != nil {
			return nil, nil, err
		}
		return endpoint, visitor, nil
	case EdgeAudienceInvited:
		visitor, err := edgeAccountSignIn(ctx, origin.NetworkId, user, EdgeAudienceInvited)
		if err != nil {
			return nil, nil, err
		}
		if err := edgeVisitorInvited(ctx, origin, request.UrInvites, visitor.userId); err != nil {
			return nil, nil, err
		}
		return endpoint, visitor, nil
	default:
		signIn, err := edgeMemberSignIn(ctx, origin.NetworkId, user)
		if err != nil {
			return nil, nil, err
		}
		subjectId := signIn.UserId
		if signIn.MemberId != nil {
			subjectId = *signIn.MemberId
		}
		return endpoint, &edgeVisitor{
			audience:    EdgeAudienceMembers,
			userId:      signIn.UserId,
			subjectId:   subjectId,
			networkId:   origin.NetworkId,
			networkName: signIn.NetworkName,
		}, nil
	}
}

// Mints the code of an edge login (§7.8's issuer row): the origin's grant live,
// its callback exact, PKCE S256, a nonce, scope openid, and the visitor one the
// endpoint's audience admits, with accept_charge where the endpoint asks it.
func AuthorizeEdgeOrigin(ctx context.Context, request *AuthorizationRequest, user *AuthorizingUser) (string, error) {
	origin, isOrigin, err := resolveEdgeOrigin(ctx, request.ClientId)
	if err != nil {
		return "", err
	}
	if !isOrigin {
		return "", ErrUnknownClient
	}
	return authorizeEdgeVisitor(ctx, origin, request, user)
}

func authorizeEdgeVisitor(ctx context.Context, origin *EdgeOrigin, request *AuthorizationRequest, user *AuthorizingUser) (codeStr string, returnErr error) {
	endpoint, visitor, err := validateEdgeSignIn(ctx, origin, request, user)
	if err != nil {
		return "", err
	}
	authTime := user.AuthTime
	if authTime.IsZero() {
		authTime = server.NowUtc()
	}
	server.Tx(ctx, func(tx server.PgTx) {
		codeStr, returnErr = "", nil
		now := model.LockTlsSignInInTx(ctx, tx, visitor.userId, origin.Origin)
		asked := endpoint
		if endpoint.asksCharge() {
			// held, so the consent is older than a turning off that waits for it
			if pays, _ := model.HoldNetworkTeamChargesInTx(ctx, tx, visitor.networkId, origin.NetworkId); !pays {
				if endpoint.requiresCharge() || request.AcceptCharge != nil && *request.AcceptCharge {
					returnErr = ErrEdgeTeamChargesOff
					return
				}
				asked = endpoint.withoutCharge()
			}
		}
		acceptCharge, err := edgeAcceptCharge(ctx, tx, origin, request, asked, visitor)
		if err != nil {
			returnErr = err
			return
		}
		chargeGrant := ""
		if acceptCharge {
			chargeGrant, err = mintEdgeChargeGrantInTx(ctx, tx, origin, endpoint, visitor, user, now)
			switch {
			case errors.Is(err, ErrEdgeAcceptChargeUnavailable) && request.AcceptCharge == nil && !endpoint.requiresCharge():
				// Remembered consent cannot be used while grant issuance is unavailable.
				acceptCharge = false
			case err != nil:
				returnErr = err
				return
			}
		}
		scopes := []string{EdgeScopeOpenid}
		if visitor.audience != EdgeAudienceMembers {
			scopes = append(scopes, edgeAudienceScopePrefix+visitor.audience)
		}
		if endpoint.Local {
			scopes = append(scopes, edgeVisitorPaysScopePrefix+endpoint.visitorPaysText())
		}
		if acceptCharge {
			scopes = append(scopes, edgeAcceptChargeScope)
		}
		code := &AuthorizationCode{
			ClientId:            origin.Origin,
			UserId:              visitor.subjectId,
			NetworkId:           visitor.networkId,
			RedirectUri:         request.RedirectUri,
			CodeChallenge:       request.CodeChallenge,
			CodeChallengeMethod: request.CodeChallengeMethod,
			Resource:            origin.Origin,
			Scopes:              scopes,
			Nonce:               request.Nonce,
			AuthTime:            authTime,
			CreateTime:          now,
			UrClientId:          visitor.clientId,
			ChargeGrant:         chargeGrant,
		}
		codeStr, returnErr = newAuthorizationCode(code)
		if returnErr == nil {
			insertAuthorizationCodeInTx(ctx, tx, codeStr, code)
		}
	}, server.TxReadCommitted)
	return
}

// The code's audience and charge consent. The local scope records which
// authority supplied visitor_pays, including when its value is off.
func edgeCodeConsent(scopes []string) (audience string, acceptCharge bool, statedVisitorPays string, local bool) {
	audience = EdgeAudienceMembers
	for _, scope := range scopes {
		switch {
		case strings.HasPrefix(scope, edgeAudienceScopePrefix):
			audience = strings.TrimPrefix(scope, edgeAudienceScopePrefix)
		case strings.HasPrefix(scope, edgeVisitorPaysScopePrefix):
			statedVisitorPays = strings.TrimPrefix(scope, edgeVisitorPaysScopePrefix)
			local = true
		case scope == edgeAcceptChargeScope:
			acceptCharge = true
		}
	}
	return
}

// What an edge login's code redeems for: the ID token, and the charge grant
// where the visitor's consent took accept_charge (charge_grant.go).
type EdgeTokenResponse struct {
	IdToken   string `json:"id_token"`
	TokenType string `json:"token_type"`
	ExpiresIn int    `json:"expires_in"`
	// the signed TlsChargeGrant, which the front binds the visitor's
	// connections with (§13.7)
	ChargeGrant string `json:"charge_grant,omitempty"`
}

// The claims of an edge login's ID token (§7.8; the plan's section 3).
type EdgeIdTokenClaims struct {
	Nonce string `json:"nonce"`
	// the origin's network under members, the visitor's own under accounts
	// and invited
	NetworkId server.Id `json:"network_id"`
	// that network's name, read at the redemption
	NetworkName string `json:"network_name,omitempty"`
	// members alone: the user whose membership sub names
	UrUserId *server.Id `json:"ur_user_id,omitempty"`
	// accounts and invited: the client that signed in, absent where the
	// sign-in held none (tls-signin-plan-client-claim)
	UrClientId *server.Id `json:"ur_client_id,omitempty"`
	// a program share host's alone: the audience the visitor signed in under,
	// members or accounts, which the front compares with the share's
	UrAudience string `json:"ur_audience,omitempty"`
	gojwt.RegisteredClaims
}

// Redeems an edge login's code: the origin's grant still live, or a local
// network's host still one of its names, and of the audience the code was
// minted under, the code its own, its callback and PKCE verifier exact, once.
// A local network's endpoint takes the visitor_pays its front stated. A
// change in policy source requires a fresh code. Logs the login to api's service log alone, and remembers
// the sign-in where its consent applied.
func ExchangeEdgeCode(ctx context.Context, args *ExchangeCodeArgs) (*EdgeTokenResponse, error) {
	origin, isOrigin, err := resolveEdgeOrigin(ctx, args.ClientId)
	if err != nil {
		return nil, err
	}
	if !isOrigin {
		return nil, ErrUnknownClient
	}
	endpoint, err := edgeOriginEndpoint(ctx, origin, server.NowUtc())
	if err != nil {
		return nil, err
	}
	if args.RedirectUri != origin.RedirectUri() {
		return nil, ErrInvalidRedirect
	}
	// A program share host's code is held to the audience it was minted under
	// and to the network's setting now, whichever is narrower.
	peeked, found := peekAuthorizationCode(ctx, args.Code)
	if found {
		codeAudience, _, _, _ := edgeCodeConsent(peeked.Scopes)
		endpoint = endpoint.withAudience(codeAudience)
	}
	members := endpoint.audienceClass() == EdgeAudienceMembers
	// A code names the sign-in that authorized it: a membership under members,
	// an account's network otherwise. Removal or a rejoin between authorization
	// and redemption must not turn that code into a fresh session. Checked
	// before the redemption too, so a gone sign-in's code is refused as a
	// visitor's ahead of the redemption's credential check
	// (credentialCurrentInTx), which finds no user behind it; checked again
	// after, which a removal racing the redemption meets.
	if found {
		if members && !edgeCodeMembershipCurrent(ctx, peeked.UserId, origin.NetworkId) {
			return nil, ErrEdgeVisitorRefused
		}
		if !members && !edgeCodeAccountCurrent(ctx, peeked.UserId, peeked.NetworkId) {
			return nil, ErrEdgeVisitorRefused
		}
	}
	code, err := RedeemAuthorizationCode(ctx, args.Code, origin.Origin, args.RedirectUri, args.CodeVerifier, origin.Origin, false)
	if err != nil {
		return nil, err
	}
	audience, acceptCharge, statedVisitorPays, local := edgeCodeConsent(code.Scopes)
	// an audience changed since the code: the visitor signs in again under the
	// endpoint's audience now, never under the one it was admitted by
	if audience != endpoint.audienceClass() {
		return nil, fmt.Errorf("%w: the origin's audience changed after the authorization", ErrInvalidCode)
	}
	if local != endpoint.Local {
		return nil, fmt.Errorf("%w: the origin's policy source changed after the authorization", ErrInvalidCode)
	}
	endpoint, err = endpoint.withStatement(statedVisitorPays)
	if err != nil {
		return nil, fmt.Errorf("%w: the code's visitor_pays", ErrInvalidCode)
	}
	now := server.NowUtc()
	visitor := &edgeVisitor{
		audience:  audience,
		subjectId: code.UserId,
		networkId: code.NetworkId,
		clientId:  code.UrClientId,
	}
	if members {
		if code.NetworkId != origin.NetworkId {
			return nil, ErrInvalidCode
		}
		userId, current := edgeCodeMembershipUser(ctx, code.UserId, origin.NetworkId)
		if !current {
			return nil, ErrEdgeVisitorRefused
		}
		visitor.userId = userId
	} else {
		if !edgeCodeAccountCurrent(ctx, code.UserId, code.NetworkId) {
			return nil, ErrEdgeVisitorRefused
		}
		visitor.userId = code.UserId
	}
	visitor.networkName = networkNameForNetwork(ctx, visitor.networkId)
	settings := currentEdgeLoginSettings()
	tokenArgs := edgeIdTokenArgsOf(origin.Origin, visitor, code.Nonce)
	tokenArgs.ProgramShare = endpoint.ProgramShare
	if local && !endpoint.ProgramShare {
		// Accounts and invited fronts require this signed claim. The local
		// authority verifies only membership, so the token carries no such claim.
		// A program page's front takes any account and shows who signed in.
		tokenArgs.NetworkName = ""
	}
	idToken, err := mintEdgeIdToken(tokenArgs, now, settings)
	if err != nil {
		return nil, err
	}
	chargeGrant, err := completeEdgeSignIn(ctx, origin, endpoint, visitor, args.Code, code, acceptCharge)
	if err != nil {
		return nil, err
	}
	// api's 7-day service log (api-11): the published origin is public, every
	// id opaque; never an email, a hash or a name
	clientText := "none"
	if visitor.clientId != nil {
		clientText = visitor.clientId.String()
	}
	glog.Infof(
		"[oauth]edge login audience=%s subject=%s network=%s client=%s origin=%s nonce=%s\n",
		visitor.audience,
		visitor.subjectId,
		visitor.networkId,
		clientText,
		origin.Origin,
		code.Nonce,
	)
	return &EdgeTokenResponse{
		IdToken:     idToken,
		TokenType:   "Bearer",
		ExpiresIn:   int(settings.IdTokenDuration / time.Second),
		ChargeGrant: chargeGrant,
	}, nil
}

// A per-call test barrier before writing remembered consent.
type edgeBeforeRememberSignInKey struct{}

// Writes the grant and remembered sign-in together, ordered against authorization and revocation at this site.
func completeEdgeSignIn(ctx context.Context, origin *EdgeOrigin, endpoint *EdgeEndpoint, visitor *edgeVisitor, codeStr string, code *AuthorizationCode, acceptCharge bool) (chargeGrant string, returnErr error) {
	if !server.SidecarMg5Linked() {
		return "", nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		chargeGrant, returnErr = "", nil
		now := model.LockTlsSignInInTx(ctx, tx, visitor.userId, origin.Origin)
		var codeActive bool
		server.Raise(tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM oauth_authorization_code
			WHERE code_hash = $1 AND redeem_time IS NOT NULL AND $2 < expire_time AND create_time < expire_time)`,
			tokenHash(codeStr), now,
		).Scan(&codeActive))
		if !codeActive {
			returnErr = fmt.Errorf("%w: edge consent has ended", ErrInvalidCode)
			return
		}
		if acceptCharge {
			switch model.HoldTlsChargePayerInTx(ctx, tx, visitor.networkId, visitor.userId, origin.NetworkId, code.CreateTime) {
			case model.TlsChargePayerStands:
				var consentRevoked bool
				chargeGrant, consentRevoked = issueEdgeChargeGrantInTx(ctx, tx, origin, endpoint, visitor, code, now)
				if consentRevoked {
					return
				}
			case model.TlsChargePayerOff:
				// the team stopped paying at other networks' sites since the consent. A site that only asks pays
				// itself, and one that requires it asks anew, where the page says why
				if endpoint.requiresCharge() {
					returnErr = fmt.Errorf("%w: the team stopped paying after the consent", ErrInvalidCode)
					return
				}
			default:
				// the visitor left the network that would pay after the redemption looked: it signs in to nothing
				returnErr = ErrEdgeVisitorRefused
				return
			}
		}
		if endpoint.consentApplies() {
			if observe, ok := ctx.Value(edgeBeforeRememberSignInKey{}).(func()); ok {
				observe()
			}
			model.UpsertTlsSignInInTx(ctx, tx, &model.TlsSignIn{
				UserId:       visitor.userId,
				NetworkId:    visitor.networkId,
				Origin:       origin.Origin,
				ClientId:     visitor.clientId,
				LastTime:     now,
				AcceptCharge: chargeGrant != "",
			})
		}
	}, server.TxReadCommitted)
	return
}

// Whether the id an edge login's code names, a membership's or a personal
// network owner's user's, still signs in to networkId as that same id.
func edgeCodeMembershipCurrent(ctx context.Context, codeUserId server.Id, networkId server.Id) bool {
	_, current := edgeCodeMembershipUser(ctx, codeUserId, networkId)
	return current
}

// edgeCodeMembershipCurrent with the user behind the code's id.
func edgeCodeMembershipUser(ctx context.Context, codeUserId server.Id, networkId server.Id) (userId server.Id, current bool) {
	userId = codeUserId
	if member := model.GetNetworkMember(ctx, codeUserId); member != nil {
		userId = member.UserId
	}
	signIn := model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc())
	if signIn == nil {
		return userId, false
	}
	if signIn.MemberId != nil {
		return userId, *signIn.MemberId == codeUserId
	}
	return userId, signIn.UserId == codeUserId
}

// Whether the user an accounts or invited code names still signs in to the
// network it named. A membership's id is no user's: such a code was minted
// under members, and redeems nothing here.
func edgeCodeAccountCurrent(ctx context.Context, userId server.Id, networkId server.Id) bool {
	if model.GetNetworkMember(ctx, userId) != nil {
		return false
	}
	return model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc()) != nil
}

// What an unexpired code names, read without redeeming it.
type peekedAuthorizationCode struct {
	UserId    server.Id
	NetworkId server.Id
	Scopes    []string
}

// The user, network and scopes an unexpired code names, read without
// redeeming it; false for a code that does not exist.
func peekAuthorizationCode(ctx context.Context, codeStr string) (peeked *peekedAuthorizationCode, found bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT user_id, network_id, scope FROM oauth_authorization_code
			WHERE code_hash = $1 AND redeem_time IS NULL AND $2 < expire_time
		`, tokenHash(codeStr), server.NowUtc())
		server.WithPgResult(result, err, func() {
			if result.Next() {
				peeked = &peekedAuthorizationCode{}
				scope := ""
				server.Raise(result.Scan(&peeked.UserId, &peeked.NetworkId, &scope))
				peeked.Scopes = ParseScope(scope)
				found = true
			}
		})
	})
	return
}

// What an edge login's ID token names (EdgeIdTokenClaims).
type EdgeIdTokenArgs struct {
	// the aud: the origin as its client_id writes it
	Origin string
	// members, accounts or invited
	Audience    string
	SubjectId   server.Id
	NetworkId   server.Id
	NetworkName string
	// members alone: the user behind the membership
	UserId *server.Id
	// accounts and invited: the client that signed in, nil for none
	ClientId *server.Id
	Nonce    string
	// a program share host's token, which names Audience as ur_audience
	ProgramShare bool
}

// The token's args for a visitor: ur_user_id under members, ur_client_id
// under accounts and invited.
func edgeIdTokenArgsOf(origin string, visitor *edgeVisitor, nonce string) *EdgeIdTokenArgs {
	args := &EdgeIdTokenArgs{
		Origin:      origin,
		Audience:    visitor.audience,
		SubjectId:   visitor.subjectId,
		NetworkId:   visitor.networkId,
		NetworkName: visitor.networkName,
		Nonce:       nonce,
	}
	if visitor.audience == EdgeAudienceMembers {
		userId := visitor.userId
		args.UserId = &userId
	} else {
		args.ClientId = visitor.clientId
	}
	return args
}

// An edge login's ID token, signed by the id- key set at now.
func MintEdgeIdToken(args *EdgeIdTokenArgs, now time.Time) (string, error) {
	return mintEdgeIdToken(args, now, currentEdgeLoginSettings())
}

func mintEdgeIdToken(args *EdgeIdTokenArgs, now time.Time, settings *EdgeLoginSettings) (string, error) {
	signingKey, err := SigningKeyOf(SignerKeySetId)
	if err != nil {
		return "", err
	}
	claims := &EdgeIdTokenClaims{
		Nonce:       args.Nonce,
		NetworkId:   args.NetworkId,
		NetworkName: args.NetworkName,
		RegisteredClaims: gojwt.RegisteredClaims{
			Issuer:    Issuer(),
			Subject:   args.SubjectId.String(),
			Audience:  gojwt.ClaimStrings{args.Origin},
			IssuedAt:  gojwt.NewNumericDate(now),
			ExpiresAt: gojwt.NewNumericDate(now.Add(settings.IdTokenDuration)),
			ID:        server.NewId().String(),
		},
	}
	if args.Audience == EdgeAudienceMembers {
		claims.UrUserId = args.UserId
	} else {
		claims.UrClientId = args.ClientId
	}
	if args.ProgramShare {
		claims.UrAudience = args.Audience
	}
	token := gojwt.NewWithClaims(SigningMethodPair, claims)
	token.Header["kid"] = signingKey.Kid
	return token.SignedString(signingKey)
}

var ErrEdgeIdTokenInvalid = errors.New("edge id token invalid")

// Verifies an edge login's ID token as an origin's front does (§7.8's front
// row): the id- set's signature, the issuer, aud the origin, the nonce its
// cookie holds and exp at now. Which visitor the endpoint's audience counts is
// the front's.
func VerifyEdgeIdToken(tokenStr string, origin string, nonce string, now time.Time) (*EdgeIdTokenClaims, error) {
	claims := &EdgeIdTokenClaims{}
	_, err := gojwt.ParseWithClaims(
		tokenStr,
		claims,
		func(token *gojwt.Token) (any, error) {
			kid, ok := token.Header["kid"].(string)
			if !ok {
				return nil, errors.New("no kid")
			}
			key := verificationKeyOf(SignerKeySetId, kid)
			if key == nil {
				return nil, fmt.Errorf("no id- key %s", kid)
			}
			return key.PairPublicKey(), nil
		},
		gojwt.WithValidMethods([]string{SignerAlgPair}),
		gojwt.WithIssuer(Issuer()),
		gojwt.WithAudience(origin),
		gojwt.WithExpirationRequired(),
		gojwt.WithTimeFunc(func() time.Time { return now }),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrEdgeIdTokenInvalid, err)
	}
	if claims.Nonce == "" || claims.Nonce != nonce {
		return nil, fmt.Errorf("%w: nonce", ErrEdgeIdTokenInvalid)
	}
	return claims, nil
}

// Where the id- set's public keys are served.
func EdgeJwksUri() string {
	return fmt.Sprintf("%s/.well-known/ur/id-jwks.json", Issuer())
}

// GET /.well-known/ur/id-jwks.json: the id- set's public keys, which an edge
// origin's front verifies its ID tokens with.
func EdgeJwksHandler(w http.ResponseWriter, r *http.Request) {
	writeJson(w, http.StatusOK, PublicJwks(SignerKeySetId))
}

// GET /oauth/authorize: §7.8 sends a visitor here, while the authorization
// endpoint this issuer advertises is ur.io's consent page, where the session
// lives. Forwards there with the query unchanged, an invited endpoint's
// ur_invite values among it.
func AuthorizeRedirectHandler(w http.ResponseWriter, r *http.Request) {
	target, err := url.Parse(AuthorizeEndpoint())
	if err != nil || target.Scheme != "https" && target.Scheme != "http" {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	target.RawQuery = r.URL.RawQuery
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// The endpoint a projection's AclState publishes, now, at host on port, where
// its grant signs visitors in: what an EdgeLoginSource over §8.9's gate cache
// answers for a network (QD-723; owner decision 811). It is ACL-M5-01's
// AclState.PublishGrant for tls/<port>/<host> in http mode, asked of each
// sidecar the state admits, so it carries every rule of §8.10's: a rule binding
// another port's socket gives nothing here, publish needs listen on the bound
// socket, rules that disagree give none, and a parked or suspended sidecar
// holds no grant. The issuer names no listener, so every admitted sidecar's
// grant whose audience signs visitors in (members, members-device, accounts or
// invited) counts, and where two disagree the closed reading stands, field by
// field: the audience members, the network's own and the narrowest sign-in,
// visitor_pays off, so no visitor is charged on a grant its publishers do not
// agree on, and open_routes false. A link or public grant signs no one in, and
// nil answers none.
func AclEdgeEndpointGrant(acl *sidecar.AclState, host string, port int, now time.Time) *EdgeEndpoint {
	if acl == nil || host == "" || port <= 0 || sidecar.ProgramShareLabelReserved(host) || sidecar.AssistantLabelReserved(host) {
		return nil
	}
	socketName := "tls/" + strconv.Itoa(port) + "/" + host
	if name, namespace, err := sidecar.ParseSocketName(socketName); err != nil || namespace != sidecar.SocketNamespaceTls || name != socketName {
		return nil
	}
	var endpoint *EdgeEndpoint
	for _, sidecarId := range acl.View().SidecarIds() {
		grant, decision := acl.PublishGrant(sidecar.AclSidecarSubject(sidecarId), socketName, protocol.AclAppMode_ACL_APP_MODE_HTTP, now)
		if !decision.Allowed || grant == nil {
			continue
		}
		switch grant.Audience {
		case protocol.AclAudience_ACL_AUDIENCE_MEMBERS, protocol.AclAudience_ACL_AUDIENCE_MEMBERS_DEVICE,
			protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclAudience_ACL_AUDIENCE_INVITED:
		default:
			continue
		}
		visitorPays := grant.VisitorPays
		if visitorPays == protocol.AclVisitorPays_ACL_VISITOR_PAYS_UNSPECIFIED {
			visitorPays = protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF
		}
		if endpoint == nil {
			endpoint = &EdgeEndpoint{Audience: grant.Audience, VisitorPays: visitorPays, OpenRoutes: grant.OpenRoutes}
			continue
		}
		if endpoint.Audience != grant.Audience {
			endpoint.Audience = protocol.AclAudience_ACL_AUDIENCE_MEMBERS
		}
		if endpoint.VisitorPays != visitorPays {
			endpoint.VisitorPays = protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF
		}
		if endpoint.OpenRoutes != grant.OpenRoutes {
			endpoint.OpenRoutes = false
		}
	}
	return endpoint
}

// §12.7's system hosts, which every network, alias and scope zone keeps for the
// platform: the bounce zone b and the mx, mail and mta-sts hosts. ScreenHost
// denies each to a network's own registrations, so no front of the network's
// serves one, mta-sts registering only as the system publish (§13.9), public,
// which signs no one in. sidecar's screenZoneSystemHosts and dnsservice's
// dnsUserRefusedHostLabels name the same four. Labels of the zone's layout,
// not tunables.
var edgeCommunityPlatformHosts = []string{"b", "mx", "mail", "mta-sts"}

// The endpoint a network whose log is in a local store, Community's, publishes
// at host on port (D-TLS-16; §7.8's issuer and accounts rows; owner decision
// 816): api holds no projection and no grant of it, so the network's names
// alone answer, the gates checking only that both ends are its clients. The
// network is the one the origin's label or alias names (ResolveOrigin), and
// host one of its names: a host of its zone that a tls/ registration on port
// takes as written, the apex @ included, on one of the four tlsedge ports. A
// scope host, <label>.<scope> with its dot (§13.5; Q-TLS-3), is a Team's, which
// a Community network holds none of, and gives none, as do the platform's
// hosts and any name ParseSocketName does not take as written. The front holds
// the grant's terms (§13.7): the endpoint is Local, its visitor_pays the
// front's statement (EdgeEndpoint.withStatement), off until one is read; its
// audience members, the network's own and the narrowest sign-in, since the
// front's request states none (the closed reading AclEdgeEndpointGrant takes
// for grants that disagree); and open_routes false. nil answers none.
func CommunityEdgeEndpoint(host string, port int) *EdgeEndpoint {
	if host == "" || port <= 0 || strings.Contains(host, ".") || sidecar.ProgramShareLabelReserved(host) || sidecar.AssistantLabelReserved(host) || slices.Contains(edgeCommunityPlatformHosts, host) {
		return nil
	}
	socketName := "tls/" + strconv.Itoa(port) + "/" + host
	if name, namespace, err := sidecar.ParseSocketName(socketName); err != nil || namespace != sidecar.SocketNamespaceTls || name != socketName {
		return nil
	}
	return &EdgeEndpoint{
		Audience:    protocol.AclAudience_ACL_AUDIENCE_MEMBERS,
		VisitorPays: protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF,
		Local:       true,
	}
}
