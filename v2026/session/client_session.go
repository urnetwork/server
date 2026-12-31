// Client sessions carry request identity and authentication state through the server.
package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// https://www.rfc-editor.org/rfc/rfc6750
const authBearerPrefix = "Bearer "

// An API key (apikey) is sent as the bearer: "urn_" and 52 more characters.
const apiKeyTokenPrefix = "urn_"
const apiKeyTokenLength = 56

// The Warp ingress overwrites this with the address accepted from the client.
const urForwardedForHeader = "X-UR-Forwarded-For"

type clientObservationContextKey struct{}

// Request-scoped client identity and authentication state.
type ClientSession struct {
	Ctx    context.Context
	Cancel context.CancelFunc
	// ip:port
	ClientAddress string
	// pre-computed peppered address hash + port (see server.ClientIpHash),
	// set instead of ClientAddress when the session is reconstructed from
	// storage that persists only the hash (deferred tasks). The raw address is
	// deliberately absent on such sessions: consumers that need the ip itself
	// (geo lookup, egress parsing) get a parse error, exactly as they would for
	// any unparseable address, while consumers of ClientAddressHashPort keep
	// working against the stored hash.
	clientAddressHash     *[32]byte
	clientAddressHashPort int
	// a session a task runs with (NewDeferredClientSession): its record keeps
	// no part of the scheduling client's address (owner, 2026-12-10), so it
	// has none, and it never counts as a use of its credential's session
	deferred bool
	Header   map[string][]string
	// the host the request was addressed to: the Host header, or the
	// :authority of an h2 or h3 request, as the ingress passed it on. Empty on
	// a session that was not made from a request.
	Host       string
	ClientInfo ClientInfo
	ByJwt      *ByJwt
	// ApiKeyAuthenticated is true when the request authenticated with an API
	// key (urn_…) rather than a signed token. ByJwt is then the network
	// identity the key stands for, built for this request only: the caller
	// holds the key, not a token, so no route may sign ByJwt back to it as one.
	// Only authenticate sets it; a session built any other way never has it.
	ApiKeyAuthenticated bool
	// ApiKeyId is the agent key the request signed in with: the key itself
	// (ApiKeyAuthenticated), or an MCP token minted for it by its OAuth
	// client_credentials grant. Its caps hold what the request opens and buys,
	// and its usage counts them (model/agent_key_model.go). nil otherwise.
	ApiKeyId *server.Id
	// OAuth/MCP request identities are unsigned and cannot be renewed as logins.
	UnsignedIdentity bool
}

// Drops the request's cookie headers (cookies.go) and resolves the
// ingress-owned client address before exposing request state.
func NewClientSessionFromRequest(req *http.Request) (*ClientSession, error) {
	DropCookies(req)

	cancelCtx, cancel := context.WithCancel(req.Context())

	clientAddress, err := ResolveClientAddress(req)
	if err != nil {
		cancel()
		return nil, err
	}

	value := &ClientSession{
		Ctx:           cancelCtx,
		Cancel:        cancel,
		ClientAddress: clientAddress,
		Header:        map[string][]string(req.Header),
		Host:          req.Host,
		ClientInfo:    ClientInfoFromHeader(req.Header),
	}
	value.Ctx = context.WithValue(cancelCtx, clientObservationContextKey{}, value)
	return value, nil
}

// The client address (ip:port) that the session of a request resolved, for
// work that runs under the session's context and has no session of its own,
// such as a BeforeStateAnswer. False under any other context, and for a
// session that holds no raw address.
func ClientAddressFromContext(ctx context.Context) (string, bool) {
	clientSession, ok := ctx.Value(clientObservationContextKey{}).(*ClientSession)
	if !ok || clientSession.ClientAddress == "" {
		return "", false
	}
	return clientSession.ClientAddress, true
}

// Normalizes an ip:port pair, including ipv4-mapped ipv6.
func parseRequestAddress(raw string) (netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		// Older ingress configurations emitted IPv6 without brackets. Split at
		// the last colon only when everything before it is itself valid IPv6;
		// otherwise preserve SplitHostPort's rejection.
		lastColon := strings.LastIndexByte(raw, ':')
		if lastColon <= 0 {
			return netip.AddrPort{}, err
		}
		unbracketedAddr, unbracketedErr := netip.ParseAddr(raw[:lastColon])
		if unbracketedErr != nil || !unbracketedAddr.Is6() {
			return netip.AddrPort{}, err
		}
		host = raw[:lastColon]
		port = raw[lastColon+1:]
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.AddrPort{}, err
	}
	portNumber, err := net.LookupPort("tcp", port)
	if err != nil || portNumber < 0 || portNumber > 65535 {
		return netip.AddrPort{}, fmt.Errorf("invalid source port %q", port)
	}
	return netip.AddrPortFrom(addr.Unmap(), uint16(portNumber)), nil
}

// Fleet-standard source attribution entry point.
func ResolveClientAddressFromRequest(req *http.Request) (string, error) {
	return ResolveClientAddress(req)
}

// Uses the one header owned by every UR-controlled ingress.
//
// The ingress must overwrite X-UR-Forwarded-For with one ip:port pair from the
// socket it accepted and backend service ports must remain unreachable from
// clients. Standard X-Forwarded-For and X-Forwarded-Source-Port are deliberately
// ignored. Without the UR header, direct and internal requests use RemoteAddr.
func ResolveClientAddress(req *http.Request) (string, error) {
	remote, err := parseRequestAddress(req.RemoteAddr)
	if err != nil {
		return "", fmt.Errorf("invalid remote address %q: %w", req.RemoteAddr, err)
	}

	forwardedValues := req.Header.Values(urForwardedForHeader)
	if len(forwardedValues) == 0 {
		noteClientAddressSource(clientAddressSourcePeerAbsent)
		return remote.String(), nil
	}
	if len(forwardedValues) != 1 {
		noteClientAddressSource(clientAddressSourcePeerRepeated)
		clientAddressErrorf(
			"[session]%s must be one ingress-overwritten ip:port value; using the peer address\n",
			urForwardedForHeader,
		)
		return remote.String(), nil
	}

	forwardedValue := strings.TrimSpace(forwardedValues[0])
	if forwardedValue == "" {
		noteClientAddressSource(clientAddressSourcePeerEmpty)
		return remote.String(), nil
	}
	forwarded, err := parseRequestAddress(forwardedValue)
	if err != nil {
		noteClientAddressSource(clientAddressSourcePeerMalformed)
		// Log neither the value, which a future ingress regression could make
		// caller-controlled, nor the peer, which is the client on a direct
		// request. The fixed header name and the source counter are actionable.
		clientAddressErrorf(
			"[session]%s from the ingress peer was not one ip:port value; using the peer address\n",
			urForwardedForHeader,
		)
		return remote.String(), nil
	}
	noteClientAddressSource(clientAddressSourceUrHeader)
	return forwarded.String(), nil
}

// Creates a session for trusted in-process work.
func NewLocalClientSession(ctx context.Context, clientAddress string, byJwt *ByJwt) *ClientSession {
	cancelCtx, cancel := context.WithCancel(ctx)

	return &ClientSession{
		Ctx:           cancelCtx,
		Cancel:        cancel,
		ClientAddress: clientAddress,
		Header:        map[string][]string{},
		ByJwt:         byJwt,
	}
}

// Reconstructs a session from storage
// that persists only the peppered address hash + port (deferred tasks), never
// the raw ip:port. ClientAddress stays empty on the returned session — see
// the field comment on ClientSession.
func NewLocalClientSessionWithAddressHash(ctx context.Context, clientAddressHash [32]byte, clientPort int, byJwt *ByJwt) *ClientSession {
	cancelCtx, cancel := context.WithCancel(ctx)

	return &ClientSession{
		Ctx:                   cancelCtx,
		Cancel:                cancel,
		clientAddressHash:     &clientAddressHash,
		clientAddressHashPort: clientPort,
		Header:                map[string][]string{},
		ByJwt:                 byJwt,
	}
}

// Creates the session a task runs with, from a task record that keeps no part
// of the scheduling client's address: the session has no address, so a
// consumer that needs one gets a parse error, as for any unparseable address,
// and it never observes a use (ObserveAuthenticatedUse).
func NewDeferredClientSession(ctx context.Context, byJwt *ByJwt) *ClientSession {
	cancelCtx, cancel := context.WithCancel(ctx)

	return &ClientSession{
		Ctx:      cancelCtx,
		Cancel:   cancel,
		deferred: true,
		Header:   map[string][]string{},
		ByJwt:    byJwt,
	}
}

// Replies to a client credential's request before its client state query.
// It runs with the credential's verified client id after the signature, the
// claims, the session horizon, the session revocation marker and this
// process's remembered state refusals, and returns whether it replied. A
// reply must grant nothing: it may only report again a refusal this process
// recorded for that same client (one for the payer's balance only when the
// balance, read then, refuses it again), or refuse the request because that
// client is over its rate limit. No result of the state query is assumed.
type BeforeStateAnswer func(ctx context.Context, clientId server.Id) bool

// Sets authentication claims or returns an authentication error. A non-nil
// answer may reply to a client credential instead (see BeforeStateAnswer);
// the request is then not authenticated and ByJwt stays nil.
func (self *ClientSession) authenticate(ctx context.Context, req *http.Request, answer BeforeStateAnswer) (answered bool, returnErr error) {
	// only a resolved API key sets it, below
	self.ApiKeyAuthenticated = false
	self.ApiKeyId = nil
	if auth := req.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(auth, authBearerPrefix) {
			authStr := auth[len(authBearerPrefix):]

			if strings.HasPrefix(authStr, apiKeyTokenPrefix) {
				// handle API KEY authentication

				// The network_client_proxy_model uses a sha1 hash with a local secret to avoid a db lookup on fake api keys.
				// Could use a cryptographic hash like jwt/ncpm could be a done here to mitigate possible abuse.

				if len(authStr) != apiKeyTokenLength {
					return false, errors.New("Invalid API key.")
				}

				network := lookupApiKey(authStr, ctx)
				if network == nil {
					return false, errors.New("Invalid API key.")
				}
				// an agent key signs in only on a route that takes one
				// (agent_key_route.go)
				if network.Agent && !AgentKeyRoute(req.Context()) {
					return false, ErrAgentKeyRouteRefused
				}
				self.ByJwt = NewByJwt(
					network.NetworkId,
					network.UserId,
					network.NetworkName,
					false,
					false, // pro mode - for api keys we don't need to thread this for now
				)
				self.ApiKeyAuthenticated = true
				apiKeyId := network.ApiKeyId
				self.ApiKeyId = &apiKeyId
				if glog.V(2) {
					// the network by id only: a network's name is the person's
					// own, and no log boundary can recognize it to hash it
					glog.Infof("[session]authed via api key as %s\n", network.NetworkId)
				}
				return false, nil

			} else {
				// handle JWT authentication
				// to validate the jwt, parse it, which tests the signing key.
				// this will fail if the signature is invalid.

				byJwt, err := ParseByJwtForAudience(ctx, authStr, ByJwtAudienceApi)
				if err != nil {
					return false, err
				}
				// a reply before the client check, or a panic in it, leaves the
				// token unchecked
				oldOutcome := OldTokenUnchecked
				defer func() { CountOldToken(byJwt, OldTokenPlaceApi, oldOutcome) }()
				stateCtx := WithStateQuerySource(ctx, sessionStateQuerySource(req))
				if answer != nil && byJwt.ClientId != nil {
					// the checks ValidateByJwtState makes before its query,
					// then the answer, then only the query
					markerUnchecked, err := validateByJwtStateBeforeQuery(stateCtx, byJwt, false)
					if err != nil {
						oldOutcome = oldTokenOutcome(err)
						return false, err
					}
					if answer(stateCtx, *byJwt.ClientId) {
						return true, nil
					}
					if err := validateByJwtStateAfterBeforeQuery(stateCtx, byJwt, markerUnchecked); err != nil {
						oldOutcome = oldTokenOutcome(err)
						return false, err
					}
				} else if err := ValidateByJwtState(stateCtx, byJwt, false); err != nil {
					oldOutcome = oldTokenOutcome(err)
					return false, err
				}
				oldOutcome = OldTokenAccepted
				if glog.V(2) {
					// the network by id only, as above
					glog.Infof("[session]authed as %s (%s)\n", byJwt.UserId, byJwt.NetworkId)
				}
				self.ByJwt = byJwt
				self.ObserveAuthenticatedUse()
				return false, nil
			}
		}
	}
	return false, errors.New("Invalid auth.")
}

// Splits the normalized client address.
func (self *ClientSession) ClientIpPort() (string, int, error) {
	return server.SplitClientAddress(self.ClientAddress)
}

// Splits and parses the normalized client address.
func (self *ClientSession) ParseClientIpPort() (ip netip.Addr, port int, err error) {
	var ipStr string
	ipStr, port, err = server.SplitClientAddress(self.ClientAddress)
	if err != nil {
		return
	}
	ip, err = netip.ParseAddr(ipStr)
	return
}

// Returns the privacy-preserving address key and source port.
func (self *ClientSession) ClientAddressHashPort() (clientAddressHash [32]byte, clientPort int, err error) {
	// a session reconstructed from hash-only storage carries the hash
	// directly; there is no raw address to derive it from
	if self.clientAddressHash != nil {
		return *self.clientAddressHash, self.clientAddressHashPort, nil
	}
	var clientIp string
	clientIp, clientPort, err = server.SplitClientAddress(self.ClientAddress)
	if err != nil {
		return
	}
	clientAddressHash, err = server.ClientIpHash(clientIp)
	return
}

// Returns a session view with updated authentication claims. The view does not
// carry ApiKeyAuthenticated: byJwt replaces the identity the key stood for.
func (self *ClientSession) WithByJwt(byJwt *ByJwt) *ClientSession {
	return &ClientSession{
		Ctx:                   self.Ctx,
		Cancel:                self.Cancel,
		ClientAddress:         self.ClientAddress,
		clientAddressHash:     self.clientAddressHash,
		clientAddressHashPort: self.clientAddressHashPort,
		deferred:              self.deferred,
		Header:                self.Header,
		Host:                  self.Host,
		ClientInfo:            self.ClientInfo,
		ByJwt:                 byJwt,
	}
}

// Creates deterministic local state for server tests.
func Testing_CreateClientSession(ctx context.Context, byJwt *ByJwt) *ClientSession {
	cancelCtx, cancel := context.WithCancel(ctx)

	// tests commonly hand a bare &ByJwt{NetworkId, UserId} literal; tokens
	// minted or derived from it must survive full claims validation
	if byJwt != nil {
		Testing_NormalizeClaims(byJwt)
	}

	clientAddress := "0.0.0.0:0"

	return &ClientSession{
		Ctx:           cancelCtx,
		Cancel:        cancel,
		ClientAddress: clientAddress,
		Header:        map[string][]string{},
		ByJwt:         byJwt,
	}
}
