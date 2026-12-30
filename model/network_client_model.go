package model

import (
	"context"

	"encoding/json"
	// "crypto/sha256"
	"errors"
	mathrand "math/rand/v2"
	// "net"
	"net/http"
	"net/netip"
	// "regexp"
	"runtime"
	"slices"
	"strconv"
	// "strings"
	"sync"

	"bytes"
	"fmt"
	"time"

	// "github.com/twmb/murmur3"
	"maps"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
	// "github.com/urnetwork/server/ulid"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/proxy"
)

const NetworkClientHandlerHeartbeatTimeout = 60 * time.Second

// const LimitClientIdsPer24Hours = 1024
// const LimitClientIdsPerNetwork = 128
// 2025-08-29 increase this for now to allow larger providers to come online
const LimitClientIdsPerNetwork = 100000

const MaxClientRoleCount = 32
const MaxClientRoleLength = 128
const MaxClientPrincipalLength = 256

// Identifies a missing or deactivated client. Authorization callers use
// errors.Is to separate this terminal state from infrastructure failures.
var ErrActiveClientNotFound = errors.New("Client does not exist.")

// An owned child mint failed its live parent credential check. Database and
// cancellation failures unwind separately and must not become an auth refusal.
var ErrClientParentInactive = errors.New("Signed parent token is no longer active.")

// Identifies a destination that cannot participate at the contract write
// boundary. Controllers map this state to a route-specific reliability result.
var ErrContractDestinationInactive = errors.New("Contract destination is inactive.")

// aligns with `protocol.ProvideMode`
type ProvideMode = int

const (
	ProvideModeDefault          ProvideMode = -1
	ProvideModeNone             ProvideMode = 0
	ProvideModeNetwork          ProvideMode = 1
	ProvideModeFriendsAndFamily ProvideMode = 2
	ProvideModePublic           ProvideMode = 3
	ProvideModeStream           ProvideMode = 4
	// C9's Service (protocol.ProvideMode_Service): an urnetwork-edge platform
	// client and a sidecar, only for a pair a Find recorded, subprotocol only,
	// with no escrow or payout (§6.10.1, sidecar_service_contract.go). 5 is
	// connect's PublicStream, which nothing here mints.
	ProvideModeService ProvideMode = 6
)

// client_ids are globally unique addressess tantamount to IPv6
// they are never revoked once allocated, to preserve security and audit records
// because they are a finite resource, the number created is rate limited per network
// the total number active per network is also limited

func FindClientNetwork(
	ctx context.Context,
	clientId server.Id,
) (networkId server.Id, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_id
				FROM network_client
				WHERE
					client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			} else {
				returnErr = fmt.Errorf("Client does not exist.")
			}
		})
	})

	return
}

// FindActiveClientNetwork is `FindClientNetwork` restricted to active
// clients. The jwt refresh path uses this so a removed (inactive) or deleted
// client stops refreshing: the app sees the error and logs out instead of
// running against a dead client until the client row is reaped.
func FindActiveClientNetwork(
	ctx context.Context,
	clientId server.Id,
) (networkId server.Id, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_id
				FROM network_client
				WHERE
					client_id = $1 AND
					active = true
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			} else {
				returnErr = ErrActiveClientNotFound
			}
		})
	})

	return
}

// Reads both active mappings in one fresh statement and pool acquisition.
// Nil identifies an absent or inactive endpoint independently; callers retain
// their source/destination error precedence. This read does not lock either
// row or replace the contract transaction's lifecycle validation.
func FindActiveClientPairNetworks(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
) (sourceNetworkId *server.Id, destinationNetworkId *server.Id) {
	defer server.EnterContractCreationStage(ctx, server.ContractStageEndpointLookup)()
	server.Db(ctx, func(conn server.PgConn) {
		sourceNetworkId, destinationNetworkId = findActiveClientPairNetworks(ctx, conn, sourceId, destinationId)
	})
	return
}

// Two primary-key probes share one statement snapshot, including a same-client
// pair. Scalar subqueries return one row even when both mappings are absent.
func findActiveClientPairNetworks(
	ctx context.Context,
	query server.PgCanQuery,
	sourceId server.Id,
	destinationId server.Id,
) (sourceNetworkId *server.Id, destinationNetworkId *server.Id) {
	result, err := query.Query(ctx, `
		SELECT
			(SELECT network_id FROM network_client WHERE client_id = $1 AND active),
			(SELECT network_id FROM network_client WHERE client_id = $2 AND active)
	`, sourceId, destinationId)
	server.WithPgResult(result, err, func() {
		if !result.Next() {
			server.Raise(result.Err())
			server.Raise(pgx.ErrNoRows)
		}
		server.Raise(result.Scan(&sourceNetworkId, &destinationNetworkId))
	})
	return
}

// FIXME source client id. if source, tag the client as ancillary and just copy the device id from the source
// FIXME get network clients to include the source network id
type AuthNetworkClientArgs struct {
	// if omitted, a new client_id is created
	ClientId       *server.Id `json:"client_id,omitempty"`
	SourceClientId *server.Id `json:"source_client_id,omitempty"`
	Description    string     `json:"description"`
	DeviceSpec     string     `json:"device_spec"`

	// identity roles and principal, assigned at creation and immutable after.
	// Only a network-level non-guest session may set these; when omitted, the
	// session's own roles and principal (e.g. from an auth code) are inherited.
	// The values have no meaning to the network.
	Roles     []string `json:"roles,omitempty"`
	Principal string   `json:"principal,omitempty"`

	ProxyConfig *ProxyConfig `json:"proxy_config,omitempty"`

	// a new top-level client that will provide publicly. Its creation is exempt
	// from the top-level client cap and the concurrent connected client check:
	// providers do not count toward the client limit, and the connection's
	// provider intent check keeps the flag honest (provider_intent_model.go).
	// Ignored for a re-auth and for an ancillary client.
	ProvideIntent bool `json:"provide_intent,omitempty"`

	// TimeZone is the device's IANA zone (e.g. "America/Los_Angeles"),
	// Locale its BCP 47 locale ("de-DE") and Locales its languages, most
	// preferred first, of which Locale is the first: the campaign emails are
	// placed in the reader's day and written in their language from them
	// (controller/mail_context.go). Optional; kept only as the network's
	// latest values (network_mail_context), never on the client.
	TimeZone string   `json:"time_zone,omitempty"`
	Locale   string   `json:"locale,omitempty"`
	Locales  []string `json:"locales,omitempty"`

	// §7.4's marks, which `sidecar` and sdk/sidecar.go always send. A new client
	// keeps them for life (clientMarks) and its children inherit them; a
	// re-auth may repeat a client's marks but never add one.
	AdminRefused bool `json:"admin_refused,omitempty"`
	StrictExp    bool `json:"strict_exp,omitempty"`
	// §20.8's declaration, which `sidecar` sends unless `ur proxy` or a public
	// exit is set: kept for life, carried in the client's tokens and inherited
	// by its children, its window clients among them.
	DeclaresNoEgress bool `json:"declares_no_egress,omitempty"`
	// QD-1421's egress window (owner decision 797; DESIGN.md 20.8): a new child
	// of a sidecar's own client, minted for the sidecar's compute tools, that
	// inherits every mark of its parent but the no-egress declaration, so its
	// Public contracts pass while its parent and the parent's other windows stay
	// refused; its token carries the egress_window claim. Never with
	// declares_no_egress, forward_only, ephemeral or a proxy. A re-auth of such a
	// window may name it again.
	EgressWindow bool `json:"egress_window,omitempty"`
	// §18.6's mark an sdk sets on its device client once its forwarding role
	// leaves legacy (owner decision 106): kept for life and inherited.
	AclEnforcing bool `json:"acl_enforcing,omitempty"`
	// A new ephemeral client (§7.7): its lease is inserted with it and the reply
	// returns its close capability once. Top-level, or the child that a sidecar's
	// own client mints for one run of a Go app (ephemeralMintAdmitted). Refused
	// for any other child and for a re-auth.
	Ephemeral bool `json:"ephemeral,omitempty"`
	// §7.4's forwarding client F of a sidecar (owner decision 197): minted by
	// the sidecar's own client token with its proof, as that client's child,
	// strict_exp and admin_refused too, kept for life and inherited by F's
	// children (network_client_owner_model.go's checkForwardOnlyMint).
	ForwardOnly bool `json:"forward_only,omitempty"`
	// The ClientKey, Ed25519, 32 bytes, of a new forwarding client or of the
	// sidecar an app enrolls as its device client's child: with no binding, what
	// the client's proofs are checked against, and what a repeat of a mint whose
	// answer was lost finds the client by.
	ClientPublicKey []byte `json:"client_public_key,omitempty"`

	// what POST /network/enroll adds to the mint (EnrollNetworkClient), which no
	// request body can set
	enrollment *networkClientEnrollment
}

type ProxyConfig struct {
	LockCallerIp bool     `json:"lock_caller_ip"`
	LockIpList   []string `json:"lock_ip_list"`

	HttpsRequireAuth bool `json:"https_require_auth"`
	EnableWg         bool `json:"enable_wg"`
	// WgPresharedKey, with EnableWg, asks for a WireGuard config with a shared
	// secret (network_client_proxy_wg_peer_model.go). A create that cannot give
	// it one is refused. Every new config has one by default
	// (ProxyWgSecretModeAlways), so it matters only while proxy.yml sets
	// wg_preshared_key to asked or off.
	WgPresharedKey bool `json:"wg_preshared_key,omitempty"`
	// EnableOpenVpn gives the proxy an OpenVPN profile
	// (network_client_proxy_openvpn_model.go). UR Pro only; a proxy carries
	// WireGuard or OpenVPN, not both.
	EnableOpenVpn bool `json:"enable_openvpn,omitempty"`
	// OpenVpnTransport is the profile's transport, udp (the default) or tcp.
	OpenVpnTransport string `json:"openvpn_transport,omitempty"`

	InitialDeviceState *ExtendedProxyDeviceState `json:"initial_device_state,omitempty"`

	// UniqueExit pins the proxy to one provider whose exit IP no other
	// unique-exit proxy of the network uses (HOSTED-PROXY-UNIQUE-EXIT.md). Pro
	// only. The location constrains where the exit is drawn from and may not
	// name one provider.
	UniqueExit bool `json:"unique_exit,omitempty"`
	// UniqueExitReplace is "auto" (the default: a failed exit is replaced by a
	// new unique one), "manual" (the exit is held until rotate-exit) or
	// "strict" (manual, and the device carries traffic only while its exit
	// answers from the address it was pinned to:
	// HOSTED-PROXY-RESIDENTIAL-LOCK.md).
	UniqueExitReplace string `json:"unique_exit_replace,omitempty"`

	// ExitClass "residential" limits the proxy's exits to providers whose
	// egress and connection addresses our ARIN classification places on a
	// consumer access ISP (proxy_exit_class_model.go). Pro only. Empty allows
	// any exit, as before.
	ExitClass string `json:"exit_class,omitempty"`
	// ExitLocationIds, with UniqueExit, draws the exit from any of these
	// countries, regions or cities in place of the device location: a set of
	// states, for example. At most UniqueExitSettings.MaxExitLocationIds.
	ExitLocationIds []server.Id `json:"exit_location_ids,omitempty"`
}

type ExtendedProxyDeviceState struct {
	ProxyDeviceState
	CountryCode string `json:"country_code,omitempty"`
}

type AuthNetworkClientResult struct {
	ByClientJwt       *string                 `json:"by_client_jwt,omitempty"`
	ClientId          *server.Id              `json:"client_id,omitempty"`
	Error             *AuthNetworkClientError `json:"error,omitempty"`
	ProxyConfigResult *ProxyConfigResult      `json:"proxy_config_result,omitempty"`
	// the client's marks: a sidecar persists its keychain only when the reply
	// confirms admin_refused (§5.6)
	AdminRefused     bool `json:"admin_refused,omitempty"`
	StrictExp        bool `json:"strict_exp,omitempty"`
	DeclaresNoEgress bool `json:"declares_no_egress,omitempty"`
	AclEnforcing     bool `json:"acl_enforcing,omitempty"`
	// an egress window's (QD-1421), which a sidecar's egress keeps nothing of a
	// window without
	EgressWindow bool `json:"egress_window,omitempty"`
	// a forwarding client's, which the VPN component's hand-off confirms
	ForwardOnly bool `json:"forward_only,omitempty"`
	// an ephemeral mint's close capability, 128 random bits returned only here
	// (§7.7); api keeps only its SHA-256
	Close string `json:"close,omitempty"`
	// with a new hosted proxy that stops at a known time: its network has no
	// Pro, and hosted proxies are becoming a part of it (hosted_proxy_plan.go).
	// Absent for every other client and at every other time.
	Plan *HostedProxiesPlan `json:"plan,omitempty"`
}

type AuthNetworkClientError struct {
	// can be a hard limit or a rate limit
	ClientLimitExceeded bool `json:"client_limit_exceeded"`
	// a plan limit refused the request and UR Pro lifts it: the network is on
	// the free tier at its concurrent connected top-level client limit
	// (pro.yml concurrent_clients), its hosted proxy cap or create rate, or a
	// Pro-only feature. The client should surface an upgrade prompt.
	// Corresponds to HTTP 402 semantics for an agent. A refusal with
	// ClientLimitExceeded and without this is one no upgrade lifts: a Pro
	// network at the Pro limit, an Embed plan's allowance, or the top-level
	// client cap; the client should say how to free a slot instead.
	UpgradeRequired bool `json:"upgrade_required,omitempty"`
	// which plan rule refused, for the refusals a client tells apart:
	// ReasonProxyProRequired. Empty for every other refusal. A client decides on
	// it first, then on UpgradeRequired.
	Reason string `json:"reason,omitempty"`
	// a unique-exit create found no exit the network could take in the
	// location. Nothing was created and the proxy cap was not spent, but the
	// attempt counts toward the create rate, like a create.
	NoUniqueSupply bool `json:"no_unique_supply,omitempty"`
	// a residential-locked create (exit_class) without unique_exit found no
	// residential exit in the location. Nothing was created and the proxy cap
	// was not spent, but the attempt counts toward the create rate, like a
	// create.
	NoResidentialSupply bool `json:"no_residential_supply,omitempty"`
	// a WireGuard config with a shared secret was asked for and cannot be made
	// right now. Nothing was created, and neither the proxy cap nor the create
	// rate was spent.
	WgPresharedKeyUnavailable bool `json:"wg_preshared_key_unavailable,omitempty"`
	// an OpenVPN proxy was asked for and no proxy host can serve OpenVPN right
	// now. Nothing was created, and neither the proxy cap nor the create rate
	// was spent.
	OpenVpnUnavailable bool `json:"openvpn_unavailable,omitempty"`
	// the agent key the request signed in with refused it: revoked, at its
	// transfer cap, or at a location it does not allow (agent_key_model.go).
	// Nothing was created.
	AgentKeyRefused string `json:"agent_key_refused,omitempty"`
	// with a refusal by the hosted proxy create rate, the seconds until the
	// network may create again (the start of the next minute)
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	Message           string `json:"message"`
	// Message for an agent, set where Message offers UR Pro (AgentMessage)
	agentMessage string
	// the refusal's structured code, which a client reads in place of the
	// message: not_preview for the preview refusal (D-TRUST-3, owner decision
	// 326), the code POST /network/enroll answers it with. Empty, and so absent
	// from the body, for every other refusal, so their bodies are what they were
	Code string `json:"code,omitempty"`
	// with ClientLimitExceeded, which limit of the plan refused, as a
	// sidecar.QuotaRefusal names it: the devices connected at once
	// (concurrent_clients), the limit, and how many count now. Absent from every
	// other refusal, an Embed plan's create cap among them.
	LimitKey string `json:"limit_key,omitempty"`
	Limit    int64  `json:"limit,omitempty"`
	Used     int64  `json:"used,omitempty"`
}

type ProxyConfigResult struct {
	KeepaliveSeconds int `json:"keepalive_seconds"`
	ProxyClient
	// the unique exit of a proxy created with unique_exit
	Exit *ProxyExit `json:"exit,omitempty"`
	// the OpenVPN profile of a proxy created with enable_openvpn, shown here
	// and never again
	OpenVpnProfile *OpenVpnProfile `json:"openvpn_profile,omitempty"`
}

type ProxyAuthResult struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// validateClientIdentityArgs resolves the roles and principal a new client or
// auth code is created with. Explicit values require a network-level session
// on an account with at least one real auth method; when omitted, the
// session's own roles and principal are inherited.
//
// This checks HasAnyAuthMethod rather than session.ByJwt.GuestMode: guest
// signup is retired, but legacy guest accounts (auth_type = 'guest', zero
// rows in any auth table) still exist and their JWTs still carry a stale
// GuestMode claim that RefreshToken unconditionally zeroes out on the very
// next refresh regardless of real account state. A live auth-method check
// is the only signal that's both accurate for a still-bare guest and
// self-healing the moment that guest adds a real method via AddAuth.
func validateClientIdentityArgs(
	roles []string,
	principal string,
	clientSession *session.ClientSession,
) (resolvedRoles []string, resolvedPrincipal string, message string) {
	if 0 < len(roles) || principal != "" {
		if clientSession.ByJwt.ClientId != nil || !HasAnyAuthMethod(clientSession.Ctx, clientSession.ByJwt.UserId) {
			message = "Roles and principal can only be assigned by a network session."
			return
		}
	} else {
		// inherit the session identity (e.g. a session logged in with an auth code)
		roles = clientSession.ByJwt.Roles
		principal = clientSession.ByJwt.Principal
	}

	if MaxClientRoleCount < len(roles) {
		message = fmt.Sprintf("Too many roles (limit %d).", MaxClientRoleCount)
		return
	}
	if MaxClientPrincipalLength < len(principal) {
		message = fmt.Sprintf("Principal too long (limit %d).", MaxClientPrincipalLength)
		return
	}
	rolesSet := map[string]bool{}
	for _, role := range roles {
		if role == "" || MaxClientRoleLength < len(role) {
			message = fmt.Sprintf("Invalid role (limit %d).", MaxClientRoleLength)
			return
		}
		rolesSet[role] = true
	}
	resolvedRoles = slices.Collect(maps.Keys(rolesSet))
	slices.Sort(resolvedRoles)
	resolvedPrincipal = principal
	return
}

func AuthNetworkClient(
	authClient *AuthNetworkClientArgs,
	clientSession *session.ClientSession,
) (authClientResult *AuthNetworkClientResult, authClientError error) {
	return authNetworkClient(authClient, clientSession, nil)
}

// A local owner supplies cryptographically verified parent claims. Their live
// state is checked in every mint transaction before any client/device write;
// the verified device replaces the otherwise separate source-device lookup.
func AuthNetworkClientFromParent(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) (*AuthNetworkClientResult, error) {
	if authClient == nil || authClient.ClientId != nil || authClient.SourceClientId == nil ||
		clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil ||
		clientSession.ByJwt.DeviceId == nil || *authClient.SourceClientId != *clientSession.ByJwt.ClientId {
		return nil, errors.New("Client mint requires its credential's parent.")
	}
	return authNetworkClientWithParentState(authClient, clientSession, nil, true)
}

// The optional registration owner is created only by the versioned endpoint.
// Ordinary client creation retains its original request and response contract.
func authNetworkClient(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession, registration *networkClientRegistrationOwner) (authClientResult *AuthNetworkClientResult, authClientError error) {
	return authNetworkClientWithParentState(authClient, clientSession, registration, false)
}

// Every client a session opens is opened here, whichever route or caller asks:
// POST /network/auth-client, the versioned registration, the hosted MCP, a
// local owner's child, the prober. So an agent key's caps and locations hold
// every client and proxy it opens, and every one is recorded for its revoke
// to end (agent_key_client.go).
func authNetworkClientWithParentState(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession, registration *networkClientRegistrationOwner, validateParent bool, internalProbe ...bool) (*AuthNetworkClientResult, error) {
	admission, refused := agentKeyClientAdmission(authClient, clientSession)
	if refused != nil {
		return refused, nil
	}
	result, err := mintNetworkClient(authClient, clientSession, registration, validateParent, admission, internalProbe...)
	countAuthClientHostedProxyRefusal(authClient, result)
	return result, err
}

// Parent validation belongs to the transaction that creates the child. Other
// entry points keep their existing caller-owned authentication boundary. A
// client an agent key opens is recorded as the key's in that transaction too,
// and its proxy is opened at the location the key was checked at.
func mintNetworkClient(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession, registration *networkClientRegistrationOwner, validateParent bool, admission agentKeyAdmission, internalProbe ...bool) (authClientResult *AuthNetworkClientResult, authClientError error) {
	// a mint refused in the transaction (409 session_limit_reached, ...) is
	// the route's answer, not a 500
	defer recoverSessionRefusal(&authClientResult, &authClientError)
	// so is a hosted proxy the cap refuses on its recount, after the
	// transaction rolled back what it wrote (lockNetworkProxyClientLimitInTx)
	defer recoverProxyClientLimitRefusal(&authClientResult, &authClientError)
	probe := len(internalProbe) > 0 && internalProbe[0]
	enrollment := authClient.enrollment
	mintCredential := clientSession.ByJwt.Renew()
	if enrollment != nil && enrollment.credential != nil {
		// a team's tagged client names the team's owner of record, while the
		// mint runs on its sponsor's sign-in (EnrollNetworkClient; QD-1194)
		mintCredential = enrollment.credential.Renew()
	}
	if clientSession.LimitedSignIn() {
		// said on the credential itself, since a proxy's session of its own
		// starts at the mint and would lose the sign-in's first time below
		mintCredential.Limited = true
	}
	// a new hosted proxy has a session of its own whatever creates it; a
	// reissue keeps the client's session (owner decision 1)
	ownSession := authClient.ProxyConfig != nil && authClient.ClientId == nil
	if !probe {
		if ownSession {
			session.PrepareOwnSessionMint(mintCredential)
		} else {
			// an enrollment is a sign-in of its own, by an auth key
			session.PrepareSessionMint(mintCredential, clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity || enrollment != nil)
		}
	}
	mint := func(ctx context.Context, tx server.PgTx, credential *session.ByJwt) (string, error) {
		if probe {
			return session.SignInternalProbeInTx(ctx, tx, credential)
		}
		kind := authClientMintKind(authClient, clientSession)
		if enrollment != nil {
			kind = "auth_key_client"
		}
		return session.RegisterAndSignInTx(ctx, tx, credential, kind, nil, false)
	}
	if registration != nil {
		registration.mintCredential = mintCredential
	}

	// a mark that cannot be kept is a refusal, never a client without it
	requestedMarks := requestedClientMarks(authClient)
	if (requestedMarks.marked() || enrollment != nil) && !server.SidecarMg0Linked() ||
		(authClient.Ephemeral || enrollment != nil || authClient.ForwardOnly) && !server.SidecarMg1Linked() ||
		authClient.ForwardOnly && !server.SidecarMg8Linked() {
		authClientResult = &AuthNetworkClientResult{
			Error: &AuthNetworkClientError{
				Message: clientMarksUnavailableMessage,
			},
		}
		return
	}
	// an egress window is a sidecar's child with no other mark (QD-1421): a new
	// one names its parent, and a re-auth names the window itself
	if authClient.EgressWindow && (authClient.DeclaresNoEgress || authClient.ForwardOnly || authClient.Ephemeral ||
		authClient.ProxyConfig != nil || (authClient.ClientId == nil && authClient.SourceClientId == nil)) {
		authClientResult = &AuthNetworkClientResult{
			Error: &AuthNetworkClientError{
				Message: clientEgressWindowMessage,
			},
		}
		return
	}
	// an ephemeral client is a new one, its lease and close capability minted
	// with it (§7.7)
	if authClient.Ephemeral && !ephemeralMintAdmitted(authClient, clientSession) {
		authClientResult = &AuthNetworkClientResult{
			Error: &AuthNetworkClientError{
				Message: clientEphemeralNewMessage,
			},
		}
		return
	}

	// a forwarding client's mint asks its source and key first, and a repeat of
	// one reissues the client it made (§7.4)
	reuseClientId, forwardOnlyMessage, err := checkForwardOnlyMint(clientSession.Ctx, authClient, clientSession)
	if err != nil {
		authClientError = err
		return
	}
	if forwardOnlyMessage != "" {
		authClientResult = &AuthNetworkClientResult{
			Error: &AuthNetworkClientError{
				Message: forwardOnlyMessage,
			},
		}
		return
	}
	if reuseClientId != nil {
		reissue := *authClient
		reissue.ClientId = reuseClientId
		authClient = &reissue
	}

	// the old app window's request, made a child of the caller's own client
	// (network_client_legacy_window_mint.go)
	legacyWindowMint := false
	if authClient.ClientId == nil {
		// a client token creates only children of its own client (AUTHZ1.md).
		// A top-level client needs the network credential, and another
		// client's id answers as a client that does not exist. Only the plain
		// mint of a signed client token takes the old window's request
		if callerClientId := clientSession.ByJwt.ClientId; callerClientId != nil {
			legacyWindowMintAllowed := registration == nil && !validateParent && !probe && !clientSession.UnsignedIdentity
			var refusal *AuthNetworkClientError
			refusal, legacyWindowMint = applyClientTokenMintSource(
				authClient,
				*callerClientId,
				clientSession.ByJwt.NetworkId,
				legacyWindowMintAllowed,
				server.NowUtc(),
			)
			if refusal != nil {
				authClientResult = &AuthNetworkClientResult{
					Error: refusal,
				}
				return
			}
			if legacyWindowMint {
				legacyCallerClientId := *callerClientId
				defer func() {
					observeLegacyWindowMintResult(legacyCallerClientId, clientSession.ByJwt.NetworkId, authClientResult, authClientError, server.NowUtc())
				}()
			}
		}

		roles, principal, message := validateClientIdentityArgs(authClient.Roles, authClient.Principal, clientSession)
		if message != "" {
			authClientResult = &AuthNetworkClientResult{
				Error: &AuthNetworkClientError{
					Message: message,
				},
			}
			return
		}

		// Hosted proxies are part of Pro (hosted_proxy_plan.go). Refused before
		// the rest of the request is looked at, so a refusal looks up no exit and
		// spends neither the network's proxy cap nor its create rate.
		hostedProxies := HostedProxies{}
		if authClient.ProxyConfig != nil {
			var refusal *AuthNetworkClientError
			hostedProxies, refusal = HostedProxyAdmission(clientSession.Ctx, clientSession.ByJwt.NetworkId, server.NowUtc())
			if refusal != nil {
				authClientResult = &AuthNetworkClientResult{Error: refusal}
				return
			}
		}

		// the hosted proxy device applies the initial performance profile at
		// every creation, so a profile connect refuses is refused here, before
		// anything is created. The profile is client input: a refusal is
		// counted, its detail is logged only at V(1), and the message names
		// only the caller's own values.
		validateProxyConfigArgs := func() string {
			proxyConfig := authClient.ProxyConfig
			if proxyConfig == nil || proxyConfig.InitialDeviceState == nil {
				return ""
			}
			err := validatePerformanceProfile(proxyConfig.InitialDeviceState.PerformanceProfile)
			if err == nil {
				return ""
			}
			proxyInvalidPerformanceProfilesAuthClient.Inc()
			if glog.V(1) {
				glog.Infof("[proxy][%s]auth-client refused the initial performance profile: %s\n", clientSession.ByJwt.NetworkId, err)
			}
			return fmt.Sprintf("Invalid performance profile: %s", err)
		}
		message = validateProxyConfigArgs()
		if message != "" {
			authClientResult = &AuthNetworkClientResult{
				Error: &AuthNetworkClientError{
					Message: message,
				},
			}
			return
		}

		// the proxy's lock subnets and initial device state are resolved before
		// anything is created too, so a refusal creates nothing
		var proxyLockSubnets []netip.Prefix
		var proxyInitialDeviceState *ProxyDeviceState
		if proxyConfig := authClient.ProxyConfig; proxyConfig != nil {
			if proxyConfig.LockCallerIp {
				// the caller's ip is the server's own input, so this is an error,
				// not a refusal
				addr, _, err := clientSession.ParseClientIpPort()
				if err != nil {
					authClientError = fmt.Errorf("Could not lock caller ip")
					return
				}
				prefix, _ := addr.Prefix(addr.BitLen())
				proxyLockSubnets = append(proxyLockSubnets, prefix)
			}
			for _, lockIp := range proxyConfig.LockIpList {
				addr, err := netip.ParseAddr(lockIp)
				if err == nil {
					prefix, _ := addr.Prefix(addr.BitLen())
					proxyLockSubnets = append(proxyLockSubnets, prefix)
				} else {
					prefix, err := netip.ParsePrefix(lockIp)
					if err != nil {
						authClientResult = &AuthNetworkClientResult{
							Error: &AuthNetworkClientError{
								Message: fmt.Sprintf("Could not parse lock ip %s", lockIp),
							},
						}
						return
					}
					proxyLockSubnets = append(proxyLockSubnets, prefix)
				}
			}

			// InitialDeviceState is optional -- it is a pointer tagged
			// `omitempty`, so a caller may legitimately send a proxy_config
			// without it. Dereferencing it unconditionally panicked the whole
			// request into a 500 with no usable message.
			//
			// A zero value falls through to the "Invalid location" refusal
			// below, which is exactly what a caller who sent an empty device
			// state already got. That keeps the failure a clean, described
			// error instead of a crash.
			initialDeviceState := proxyConfig.InitialDeviceState
			if initialDeviceState == nil {
				initialDeviceState = &ExtendedProxyDeviceState{}
			}

			proxyDeviceState := initialDeviceState.ProxyDeviceState
			proxyDeviceState.Location = admission.proxyLocation
			if proxyDeviceState.Location == nil {
				proxyDeviceState.Location = proxyConfigLocation(clientSession.Ctx, proxyConfig)
			}
			if proxyDeviceState.Location == nil {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Invalid location",
					},
				}
				return
			}
			proxyDeviceState.DnsResolverSettings = proxyDnsResolverSettings(
				proxyDeviceState.DnsResolverSettings,
				proxyDeviceState.Location.CountryCode,
			)
			proxyInitialDeviceState = &proxyDeviceState
		}

		// A hosted proxy create is counted toward the network's create rate
		// (network_client_proxy_limit.go) once a call: before its search of the
		// provider pool when it needs one, and below, before the transaction,
		// when it does not. A retried tx does not count it again.
		var proxyCreateCount int64
		proxyCreateCounted := false
		var proxyCreateCountedAt time.Time
		countProxyCreate := sync.OnceFunc(func() {
			proxyCreateCountedAt = proxyClientCreateNow()
			proxyCreateCount, proxyCreateCounted = countProxyClientCreate(clientSession.Ctx, clientSession.ByJwt.NetworkId, proxyCreateCountedAt)
		})
		proxyCreateRateExceeded := func(isPro bool) bool {
			return proxyCreateCounted && proxyClientCreateRateExceeded(proxyClientCreatesPerMinute(isPro), proxyCreateCount)
		}
		// counts a create that is about to search the provider pool, and
		// refuses it over the rate, with no search. Both searches are UR Pro's,
		// so the rate is Pro's. A registration, and a hosted mint, are decided
		// in the tx, as below, where a retained one still answers
		admitProxyCreateSearch := func() *AuthNetworkClientError {
			countProxyCreate()
			if !validateParent && registration == nil && proxyCreateRateExceeded(true) {
				return proxyClientCreateRateRefusal(true, proxyCreateCountedAt)
			}
			return nil
		}

		// a WireGuard config with a shared secret needs a proxy host that sets
		// secrets. Without one the create is refused here, before its rate is
		// counted and anything is created; it never goes on without the secret.
		// nil for a create that needs none.
		var proxyWgSecretHosts map[string]map[string]map[string]int
		proxyWgSecretWanted := false
		if authClient.ProxyConfig != nil && authClient.ProxyConfig.EnableWg {
			mode := GetProxyWgSecretMode()
			hosts := LoadServerProxyConfig().Hosts
			proxyWgSecretWanted = authClient.ProxyConfig.WgPresharedKey || mode == ProxyWgSecretModeAlways
			if proxyWgSecretWanted && 0 < len(hosts) &&
				NetworkFeatureAllowed(clientSession.Ctx, clientSession.ByJwt.NetworkId, FeatureWireguardProxy) {
				capableHosts, refusal := proxyWgSecretCreateHosts(clientSession.Ctx, mode, hosts)
				if refusal != nil {
					authClientResult = &AuthNetworkClientResult{Error: refusal}
					return
				}
				proxyWgSecretHosts = capableHosts
			}
		}
		// An OpenVPN proxy needs Pro, a transport, and a proxy host block that
		// serves OpenVPN with the vault's trust. Refused here, before its rate
		// is counted and anything is created.
		var proxyOpenVpnIssuer *proxy.OpenVpnIssuer
		var proxyOpenVpnHosts map[string]map[string]map[string]int
		var proxyOpenVpnTransport string
		if authClient.ProxyConfig != nil && authClient.ProxyConfig.EnableOpenVpn {
			var refusal *AuthNetworkClientError
			proxyOpenVpnIssuer, proxyOpenVpnHosts, proxyOpenVpnTransport, refusal = proxyOpenVpnCreatePlan(
				clientSession.Ctx,
				clientSession.ByJwt.NetworkId,
				authClient.ProxyConfig,
			)
			if refusal != nil {
				authClientResult = &AuthNetworkClientResult{Error: refusal}
				return
			}
		}
		// A unique-exit proxy (proxy_unique_exit_model.go) is decided before
		// anything is created: Pro only, a location that is not one provider,
		// and an exit the network can take. A refusal here never spends the
		// network's proxy cap. One for a request that cannot be made (not Pro,
		// a bad option) spends no create rate either; one without supply does,
		// since it searched.
		var uniqueExitPlan *uniqueExitCreatePlan
		if authClient.ProxyConfig != nil && !authClient.ProxyConfig.UniqueExit {
			// a residential lock without a unique exit is decided the same way
			// (proxy_exit_class_model.go)
			if refusal := planExitClassCreate(clientSession, authClient.ProxyConfig, proxyInitialDeviceState, admitProxyCreateSearch); refusal != nil {
				authClientResult = &AuthNetworkClientResult{Error: refusal}
				return
			}
		}
		if authClient.ProxyConfig != nil && authClient.ProxyConfig.UniqueExit {
			plan, refusal := planUniqueExitCreate(clientSession, authClient.ProxyConfig, proxyInitialDeviceState, admitProxyCreateSearch)
			if refusal != nil {
				authClientResult = &AuthNetworkClientResult{Error: refusal}
				return
			}
			uniqueExitPlan = plan
		}
		// the device state the proxy is created with, and the exit it is pinned
		// to; each try of the transaction below sets them again
		var proxyCreateDeviceState *ProxyDeviceState
		var uniqueExitAssignment *proxyExitAssignment

		// Client-creation gate for the plan's concurrent connected-client limit:
		// Do not provision a new top-level client while the network is already at its
		// connected limit. Only top-level clients count and a client created with
		// provide intent is exempt, like an intent provider at connect; Pro is read
		// live rather than from the jwt's stale claim; and while the rollout is dark
		// this does no redis/db work at all. See NetworkConcurrentClientsExceeded.
		// Checked before the tx so the lookup does not hold it open. Connection
		// activation applies the same limit; see CanConnectNetworkPeer. The
		// refusal asks for an upgrade only when one lifts the limit
		// (concurrentClientLimitRefusal). A URnetwork app's sign-in skips this
		// gate and is held off at connection instead, where the app shows what
		// to do (concurrentLimitCreationExempt). A client declared no-egress is
		// a device like any other (owner decision 1515).
		var concurrentLimitRefusal *AuthNetworkClientError
		if authClient.SourceClientId == nil && !authClient.ProvideIntent && !concurrentLimitCreationExempt(authClient, clientSession) {
			concurrentLimitRefusal = networkConcurrentClientLimitRefusal(clientSession.Ctx, clientSession.ByJwt.NetworkId)
		}
		// A hosted proxy is limited on its own, and always
		// (network_client_proxy_limit.go): the network's active proxies are
		// capped and its proxy creates are rated per minute. The Embed row and
		// this create's count are read before the tx, like the concurrent limit;
		// the active proxies are counted inside it, and counted again under the
		// network's cap lock once the proxy is written.
		proxyLimitOverride, proxyLimitOverridden := 0, false
		if authClient.ProxyConfig != nil {
			proxyLimitOverride, proxyLimitOverridden = networkClientLimitOverride(clientSession.Ctx, clientSession.ByJwt.NetworkId)
			countProxyCreate()
		}
		if concurrentLimitRefusal != nil && registration == nil {
			authClientResult = &AuthNetworkClientResult{
				Error: concurrentLimitRefusal,
			}
			return
		}
		// A registration over the concurrent limit or the create cap is
		// refused here too, before the network's registration gate, its
		// allocation lock and the transaction, when no binding of it exists: a
		// fleet that keeps registering against a full network then costs a few
		// reads a request. A bound registration still resumes in the
		// transaction, over the limit or not (resumeInTx).
		if registration != nil {
			limitRefusal := concurrentLimitRefusal
			if limitRefusal == nil {
				limitRefusal = topLevelClientCapRefusalBeforeTx(clientSession.Ctx, clientSession.ByJwt.NetworkId, authClient)
			}
			if limitRefusal != nil && !registration.boundBeforeTx(clientSession.Ctx, clientSession.ByJwt.NetworkId) {
				authClientResult = &AuthNetworkClientResult{
					Error: limitRefusal,
				}
				return
			}
		}

		// the proxy's rows are written in the client's own transaction, so a
		// failure to create the proxy rolls the client back with it and hands
		// out nothing. What that transaction cannot decide is settled before it:
		// a server with no proxy hosts refuses with nothing created, and the
		// plan's features are read live, outside the transaction.
		var serverProxyConfig ServerProxyConfig
		var proxyAliasHosts ProxyAliasHosts
		var proxyClientOptions CreateProxyClientOptions
		if authClient.ProxyConfig != nil {
			networkId := clientSession.ByJwt.NetworkId

			serverProxyConfig = LoadServerProxyConfig()
			proxyAliasHosts = LoadProxyAliasHosts()
			if len(serverProxyConfig.Hosts) == 0 {
				// Log the real cause. The message returned to the caller
				// stays generic on purpose -- it crosses a trust boundary
				// and the underlying errors name server-side config -- but
				// discarding it entirely turned a one-line diagnosis
				// ("No proxy hosts available", i.e. proxy.yml has no hosts
				// block) into a multi-hour one, because the operator saw
				// only this sentence.
				glog.Errorf(
					"[proxy]could not create proxy client for network %s: %s\n",
					networkId,
					errNoProxyHosts,
				)
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Could not create proxy client",
					},
				}
				return
			}

			// SOCKS and WireGuard are Pro-only (pro.yml features): a
			// free-tier client is issued neither a SOCKS url nor a WireGuard
			// config.
			//
			// NetworkFeatureAllowed resolves Pro live (never from the jwt's
			// claim, which is stale for a user who just upgraded -- handing a
			// fresh subscriber a config with no SOCKS/WireGuard until they
			// re-auth is exactly the broken upgrade we are avoiding), and it
			// short-circuits while enforce_features is dark, so today this
			// costs no lookup and every tier still gets them.
			proxyClientOptions = CreateProxyClientOptions{
				HttpsRequireAuth: authClient.ProxyConfig.HttpsRequireAuth,
				EnableSocks:      NetworkFeatureAllowed(clientSession.Ctx, networkId, FeatureSocksProxy),
				EnableWg: authClient.ProxyConfig.EnableWg &&
					NetworkFeatureAllowed(clientSession.Ctx, networkId, FeatureWireguardProxy),
			}
			if proxyWgSecretWanted {
				// a plan that came to allow WireGuard only since the check
				// above gets none, never one without the secret
				proxyClientOptions.EnableWg = proxyClientOptions.EnableWg && proxyWgSecretHosts != nil
				proxyClientOptions.WgPresharedKey = proxyClientOptions.EnableWg
				proxyClientOptions.WgPresharedKeyHosts = proxyWgSecretHosts
			}
			if proxyOpenVpnIssuer != nil {
				proxyClientOptions.EnableOpenVpn = true
				proxyClientOptions.OpenVpnIssuer = proxyOpenVpnIssuer
				proxyClientOptions.OpenVpnHosts = proxyOpenVpnHosts
				proxyClientOptions.OpenVpnTransport = proxyOpenVpnTransport
			}
		}

		clientId := server.NewId()
		mintedDeviceId := server.NewId()
		// the proxy's mirror json and its proxy client, from the transaction
		// that committed, for the redis writes after the commit
		var proxyDeviceConfigJson []byte
		var proxyClient *ProxyClient

		registrationTxOptions := []any{server.TxReadCommitted}
		if registration != nil {
			// The first statement waits for the network's allocation lock.
			// Its following lookup must see the preceding owner's commit.
			registrationTxOptions = []any{server.TxReadCommitted}
		}
		// Hosted mint needs a fresh entitlement before its later live-parent
		// snapshot, but neither a separate pool borrower nor a TTL authority.
		// Read on the transaction's owned connection before BEGIN, and keep
		// cache publication outside the database connection's lifetime.
		//
		// The token's client_limit_upgrade claim reads the Embed allowance
		// through the process cache. Other mints read a miss before any
		// connection is checked out (networkClientLimitOverride). A hosted mint
		// reads a miss on its owned connection with the entitlement, so it still
		// borrows one pooled connection per attempt, and caches the read after
		// a successful mint, as it does the entitlement.
		var isPro bool
		var mintEntitlement proEntitlement
		var clientLimitOverride bool
		// the hosted mint's own read of the Embed allowance; nil on a cache hit
		var mintClientLimit *networkClientLimitLocalEntry
		if validateParent {
			cachedClientLimit, clientLimitCached := networkClientLimitLocal.Get(clientSession.ByJwt.NetworkId, server.NowUtc())
			clientLimitOverride = cachedClientLimit.override
			registrationTxOptions = append(registrationTxOptions, server.TxReadBeforeBegin(func(conn server.PgCanQuery) {
				mintEntitlement = loadProNetworkWithConn(clientSession.Ctx, conn, clientSession.ByJwt.NetworkId)
				observeProNetworkLoaded(clientSession.ByJwt.NetworkId)
				isPro = mintEntitlement.pro
				if !clientLimitCached {
					clientLimit := readNetworkClientLimitLocalEntry(clientSession.Ctx, conn, clientSession.ByJwt.NetworkId)
					mintClientLimit = &clientLimit
					clientLimitOverride = clientLimit.override
				}
			}))
		} else {
			_, clientLimitOverride = networkClientLimitOverride(clientSession.Ctx, clientSession.ByJwt.NetworkId)
			isPro = IsProFresh(clientSession.Ctx, &clientSession.ByJwt.NetworkId)
		}
		// a proxy create over the network's rate is refused here, before any db
		// work, once the plan is known; a registration is decided in the tx,
		// where a retained one still answers
		//
		// An Embed allowance has Pro's rate once hosted proxies are a part of
		// Pro: it is the plan for running many
		embedProxyCreateRate := proxyLimitOverridden && HostedProxiesPartOfPro(server.NowUtc())
		if proProxyCreateRate := isPro || embedProxyCreateRate; !validateParent && registration == nil && proxyCreateRateExceeded(proProxyCreateRate) {
			authClientResult = &AuthNetworkClientResult{Error: proxyClientCreateRateRefusal(proProxyCreateRate, proxyCreateCountedAt)}
			return
		}
		// one registration per network per process waits for the network's
		// allocation lock; the rest wait here, holding no pooled connection
		// (network_client_registration_gate.go). The gate opens when the
		// transaction ends, before the cache writes below.
		leaveRegistrationGate := func() {}
		if registration != nil {
			leave, err := networkClientRegistrations.enter(clientSession.Ctx, clientSession.ByJwt.NetworkId)
			if err != nil {
				authClientError = err
				return
			}
			leaveRegistrationGate = sync.OnceFunc(leave)
			defer leaveRegistrationGate()
		}
		// the proxy device config mirror's write window starts with the
		// transaction (setProxyDeviceConfigMirror)
		proxyDeviceConfigReadTime := server.NowUtc()
		server.Tx(clientSession.Ctx, func(tx server.PgTx) {
			server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, false))
			// reset in case the tx is retried on a transient error: only the
			// attempt that commits may answer or leave a proxy to publish
			authClientResult = nil
			authClientError = nil
			proxyDeviceConfigJson = nil
			proxyClient = nil
			if enrollment != nil {
				enrollment.authKey = nil
				enrollment.refusal = nil
				enrollment.mintedClientId = nil
			}

			if !validateParent {
				if err := session.ValidateByJwtStateInTx(clientSession.Ctx, tx, clientSession.ByJwt, false); err != nil {
					// an enrollment's credential is its key creator's sign-in,
					// read before this transaction: one that ended since, its
					// membership removed or past its reauth_deadline, ended the
					// creator's keys with it (§7.10), so the key is refused, never
					// the server's error. Any other caller's stays an error
					if enrollment == nil || errors.Is(err, session.ErrAuthUnavailable) {
						server.Raise(err)
					}
					enrollment.refusal = ErrAuthKeyRefused
					authClientResult = &AuthNetworkClientResult{
						Error: &AuthNetworkClientError{
							Message: networkEnrollAuthKeyInvalidMessage,
						},
					}
					return
				}
			}
			if validateParent {
				if err := session.ValidateByJwtStateInTx(clientSession.Ctx, tx, clientSession.ByJwt, true); err != nil {
					if errors.Is(err, session.ErrAuthUnavailable) {
						server.Raise(err)
					}
					authClientError = ErrClientParentInactive
					return
				}
			}
			if err := lockProberShardClientAdmissionInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId); err != nil {
				authClientError = err
				return
			}
			if registration != nil {
				retained, found := registration.resumeInTx(tx, clientSession, isPro, roles, principal)
				if found {
					authClientResult = retained
					if retained.ClientId != nil {
						clientId = *retained.ClientId
					}
					return
				}
				if concurrentLimitRefusal != nil {
					authClientResult = &AuthNetworkClientResult{Error: concurrentLimitRefusal}
					return
				}
			}
			// the new client's marks: what was asked for, and everything its parent
			// has. Decided before any write, so a refusal leaves nothing behind.
			marks := requestedMarks
			parentMarks := clientMarks{}
			if authClient.SourceClientId != nil {
				parentMarks = readClientMarksInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, *authClient.SourceClientId)
				marks = marks.union(parentMarks)
				if authClient.Ephemeral && parentMarks.forwardOnly {
					authClientResult = &AuthNetworkClientResult{
						Error: &AuthNetworkClientError{
							Message: clientEphemeralNewMessage,
						},
					}
					return
				}
			}
			if clientSession.ByJwt.StrictExp {
				marks = marks.union(clientMarks{adminRefused: true, strictExp: true})
			}
			if enrollment != nil {
				// an enrolled client is a sidecar's, whatever the request says
				// (I-6, D-TEAM-14)
				marks = marks.union(clientMarks{adminRefused: true, strictExp: true})
			}
			if authClient.EgressWindow {
				// the window inherits all but its parent's declaration (QD-1421)
				egressMarks, message := egressWindowMarks(marks, parentMarks)
				if message != "" {
					authClientResult = &AuthNetworkClientResult{
						Error: &AuthNetworkClientError{
							Message: message,
						},
					}
					return
				}
				marks = egressMarks
			}
			refuseLimitedSignInMarks(clientSession, marks)
			// a new top-level client that declares no egress is exempt from the
			// client caps for its life, so it is a strict_exp one (QD-1699). A
			// child takes its parent's marks, and a client made before this rule
			// keeps its own at a re-auth
			if authClient.SourceClientId == nil && marks.declaresNoEgress && !marks.strictExp {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: clientNoEgressStrictExpMessage,
					},
				}
				return
			}
			if message, code := refuseClientMarks(clientSession.ByJwt.NetworkId, marks, authClient.ProxyConfig != nil); message != "" {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: message,
						Code:    code,
					},
				}
				return
			}
			if proProxyCreateRate := isPro || embedProxyCreateRate; proxyCreateRateExceeded(proProxyCreateRate) {
				authClientResult = &AuthNetworkClientResult{Error: proxyClientCreateRateRefusal(proProxyCreateRate, proxyCreateCountedAt)}
				return
			}
			// the network's hosted proxy cap, 0 for none or for a client that is
			// not a proxy; recounted below once the proxy is written
			proxyLimit := 0
			if authClient.ProxyConfig != nil {
				// a Pro network that holds Pro (Founder) keeps the cap of the
				// cutoff (network_founder_model.go), read in this tx: one key
				// lookup, and for a trial at the cutoff whether it converted
				founderProxyLimit := 0
				if isPro && !proxyLimitOverridden {
					founderProxyLimit = networkFounderProxyLimitInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, isPro)
				}
				proxyLimit = proxyClientLimitFor(isPro, founderProxyLimit, proxyLimitOverride, proxyLimitOverridden)
				if 0 < proxyLimit {
					activeProxyCount := countNetworkActiveProxyClientsInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, proxyClientCountBound(proxyLimit), server.Id{})
					if proxyClientLimitCountedHook != nil {
						proxyClientLimitCountedHook(clientSession.ByJwt.NetworkId, activeProxyCount)
					}
					if proxyClientLimitReached(proxyLimit, activeProxyCount) {
						authClientResult = &AuthNetworkClientResult{
							Error: proxyClientLimitRefusal(proxyLimit, isPro),
						}
						return
					}
				}
			}
			// pin a unique-exit proxy before any of its rows exist, so an exit the
			// planned candidates lost to a concurrent create refuses with nothing
			// written
			proxyCreateDeviceState = proxyInitialDeviceState
			uniqueExitAssignment = nil
			if uniqueExitPlan != nil {
				uniqueExitAssignment = insertProxyExitAssignmentInTx(
					clientSession.Ctx,
					tx,
					clientSession.ByJwt.NetworkId,
					clientId,
					uniqueExitPlan.candidates,
					uniqueExitPlan.settings,
					server.NowUtc(),
				)
				if uniqueExitAssignment == nil {
					authClientResult = &AuthNetworkClientResult{Error: uniqueExitNoSupplyError(uniqueExitPlan.exitClass)}
					return
				}
				insertProxyUniqueExitInTx(
					clientSession.Ctx,
					tx,
					clientId,
					clientSession.ByJwt.NetworkId,
					uniqueExitPlan.replaceMode,
					uniqueExitPlan.specs,
					uniqueExitPlan.exitClass,
					server.NowUtc(),
				)
				pinnedState := *proxyInitialDeviceState
				pinnedState.Location = UniqueExitPinnedLocation(uniqueExitAssignment.ProviderClientId, uniqueExitAssignment.CountryCode)
				proxyCreateDeviceState = &pinnedState
			}
			createTime := server.NowUtc()

			var deviceId server.Id

			if authClient.SourceClientId == nil {
				// a network on an Embed plan has at most its allowance of
				// active top-level clients (network_client_limit_model.go). No
				// other network has a limit of them (owner decision 1530): what
				// counts there is how many are connected (AdmitNetworkPeer).
				// Gated by enforce_concurrent_clients: while that is dark no
				// count runs at all. A provider install (provide intent) is
				// exempt and not counted, being no peer
				// (NetworkPeerCategoryProvider), and so is a declared no-egress
				// client (§20.8). A hosted proxy is neither counted nor capped
				// here: its own cap and create rate govern it (owner decision
				// 2026-11-08).
				if Pro().EnforceConcurrentClients && !authClient.ProvideIntent && authClient.ProxyConfig == nil && !marks.declaresNoEgress {
					if networkTopLevelClientCapReached(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId) {
						authClientResult = &AuthNetworkClientResult{Error: topLevelClientCapRefusal()}
						return
					}
				}

				// an enrollment spends its auth key here, the last check before
				// the first write, so a refusal writes nothing and a key's last
				// use goes to one of two racing enrollments (ConsumeAuthKeyInTx)
				if enrollment != nil {
					if hook := Testing_EnrollBeforeConsume; hook != nil {
						hook()
					}
					authKey, err := enrollment.consume(clientSession.Ctx, tx, clientSession.ByJwt)
					if errors.Is(err, errEnrollmentMinted) {
						// an earlier try of it made its client, which
						// EnrollNetworkClient reissues; nothing is written here
						return
					}
					if errors.Is(err, ErrAuthKeyRefused) {
						enrollment.refusal = err
						authClientResult = &AuthNetworkClientResult{
							Error: &AuthNetworkClientError{
								Message: networkEnrollAuthKeyInvalidMessage,
							},
						}
						return
					}
					server.Raise(err)
					// the key names the network and creator this mint is for;
					// both are immutable, so a difference rolls the spend back.
					// The mint runs on the creator's sign-in, a tagged client's
					// sponsor, even where the client's token names a team's
					// owner of record (QD-1194)
					if authKey.AuthKeyId != enrollment.authKeyId || authKey.NetworkId != clientSession.ByJwt.NetworkId || authKey.CreatorUserId != clientSession.ByJwt.UserId {
						server.Raise(errors.New("an auth key changed its network or creator"))
					}
					enrollment.authKey = authKey
				}

				deviceId = mintedDeviceId

				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
						INSERT INTO device (
							device_id,
							network_id,
							device_name,
							device_spec,
							create_time
						)
						VALUES ($1, $2, $3, $4, $5)
					`,
					deviceId,
					clientSession.ByJwt.NetworkId,
					authClient.Description,
					authClient.DeviceSpec,
					createTime,
				))
			} else if validateParent {
				// The same snapshot just verified this exact active client and
				// claimed device. The parent's row is held (FOR KEY SHARE) until
				// the child commits, which orders the mint against the parent's
				// deactivation: a deactivation that locked the parent first leaves
				// it inactive here, and one that waits for this mint deactivates
				// the child with it (deactivateLockedNetworkClientsInTx). The key
				// share lock conflicts with that FOR UPDATE and not with the
				// parent's auth time refresh.
				parentActive := false
				result, err := tx.Query(
					clientSession.Ctx,
					`
						SELECT true
						FROM network_client
						WHERE
							client_id = $1 AND
							network_id = $2 AND
							active = true
						FOR KEY SHARE
					`,
					*authClient.SourceClientId,
					clientSession.ByJwt.NetworkId,
				)
				server.WithPgResult(result, err, func() {
					parentActive = result.Next()
				})
				if !parentActive {
					authClientError = ErrClientParentInactive
					return
				}
				deviceId = *clientSession.ByJwt.DeviceId
			} else {
				// copy the device id from the source
				// important: validate the source client id is in the same network,
				// and active: an inactive source has no lifecycle left to retire
				// the child (deactivateLockedNetworkClientsInTx). The source's row
				// is held (FOR KEY SHARE) until the child commits, which orders
				// this mint against the source's deactivation as above.
				sourceFound := false
				result, err := tx.Query(
					clientSession.Ctx,
					`
						SELECT
							device_id
						FROM network_client
						WHERE
							client_id = $1 AND
							network_id = $2 AND
							active = true
						FOR KEY SHARE
					`,
					*authClient.SourceClientId,
					clientSession.ByJwt.NetworkId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&deviceId))
						sourceFound = true
					}
				})
				// the refusal must return from the transaction callback, not
				// from the result callback above, so that nothing is written
				if !sourceFound {
					authClientResult = &AuthNetworkClientResult{
						Error: &AuthNetworkClientError{
							Message: "Client does not exist.",
						},
					}
					return
				}
				// the old window sends its own device's spec; any other spec is
				// not its request, and is refused before anything is written
				if legacyWindowMint && !legacyWindowMintDeviceSpecMatchesInTx(clientSession.Ctx, tx, deviceId, authClient.DeviceSpec) {
					authClientResult = &AuthNetworkClientResult{
						Error: &AuthNetworkClientError{
							Message: clientTokenTopLevelMintRefusalMessage,
						},
					}
					return
				}
			}

			// device_name/device_spec are written once at device creation, so a
			// device that first registered before a client fix (e.g. with a raw
			// model code like "SM-S928U1" instead of "Galaxy S24 Ultra", or the
			// legacy "New device" default) would keep the stale value forever.
			// Refresh them from the reused device's latest auth. Guarded so it is
			// safe on every re-auth (including the window clients, which send the
			// same values): the spec is only rewritten when it actually changed,
			// and the name is migrated ONLY from empty / the legacy "New device"
			// default — a user's explicit rename (any other value) is never
			// clobbered. Empty incoming values are ignored.
			if authClient.DeviceSpec != "" {
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
						UPDATE device
						SET device_spec = $2
						WHERE device_id = $1 AND device_spec IS DISTINCT FROM $2
					`,
					deviceId,
					authClient.DeviceSpec,
				))
			}
			if authClient.Description != "" {
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
						UPDATE device
						SET device_name = $2
						WHERE device_id = $1
							AND coalesce(device_name, '') IN ('', 'New device')
							AND device_name IS DISTINCT FROM $2
					`,
					deviceId,
					authClient.Description,
				))
			}

			// D-ACL-3's subject in the same statement (network_client_acl_subject.go)
			subjectColumn, subjectValue := networkClientMintAclSubjectInsert(
				newClientIsOwnAclSubject(authClient.SourceClientId, requestedMarks, parentMarks),
				"$1",
				"$6",
			)
			// The new row carries the session its credential is minted on,
			// so AssociateSessionClientInTx finds it bound and writes the row
			// no second time: a hosted child or an app's client added an
			// update of every new row on 2026-12-08, and setting the indexed
			// session_id from null puts a new entry in every index
			// (postmortem 2026-12-08-sessions-switch-on).
			newSessionId, newSessionCreateTime := newClientSessionColumns(mintCredential)
			server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`
					INSERT INTO network_client (
						client_id,
						network_id,
						device_id,
						description,
						create_time,
						auth_time,
						source_client_id,
						principal,
						session_id,
						session_create_time`+subjectColumn+`
					)
					VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9`+subjectValue+`)
				`,
				clientId,
				clientSession.ByJwt.NetworkId,
				deviceId,
				authClient.Description,
				createTime,
				authClient.SourceClientId,
				principal,
				newSessionId,
				newSessionCreateTime,
			))

			// the owner row: an enrollment's whole row (§7.7), else the marks
			// and an ephemeral mint's mark, owned by the minting user
			var ownerRow *clientOwnerInsert
			if enrollment != nil {
				ownerRow = enrollment.ownerRow(marks)
			} else if marks.marked() || authClient.Ephemeral {
				ownerUserId := clientSession.ByJwt.UserId
				ownerRow = &clientOwnerInsert{
					ownerUserId:     &ownerUserId,
					ephemeral:       authClient.Ephemeral,
					marks:           marks,
					clientPublicKey: childMintKey(authClient, parentMarks),
				}
				// Keep the authenticated membership on marked, directly minted devices too. In a team a
				// removed and rejoined member has a different member_id despite retaining the same user_id.
				if marks.adminRefused && marks.strictExp && !marks.forwardOnly {
					ownerRow.memberId = clientSession.ByJwt.MemberId
					if ownerRow.memberId == nil {
						ownerRow.memberId = &ownerUserId
					}
				}
			} else if authClient.ProxyConfig != nil && clientSession.ByJwt.MemberId != nil && server.SidecarMg0Linked() {
				// a team's hosted proxy names who opened it, since its session is
				// its own: its host loads it as that person's membership
				// (session.LoadByJwtFromClientId), it ends with that membership
				// (networkMemberClientIdsWithQuery), and without it nobody in the
				// team could end the proxy as theirs (HasOtherNetworkClients). It
				// names no membership, so it makes nobody a seat in use
				// (CountTeamSeatsInTx)
				ownerUserId := clientSession.ByJwt.UserId
				ownerRow = &clientOwnerInsert{ownerUserId: &ownerUserId}
			}
			closeCapability := ""
			if ownerRow != nil {
				insertClientOwnerInTx(clientSession.Ctx, tx, clientId, ownerRow)
				if ownerRow.ephemeral {
					closeCapability = InsertClientLeaseInTx(clientSession.Ctx, tx, clientId, createTime)
				}
			}

			if authClient.ProvideIntent && authClient.SourceClientId == nil {
				// a provider install for its life (NetworkPeerCategoryProvider)
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
						INSERT INTO network_client_provider_intent (
							client_id,
							create_time
						)
						VALUES ($1, $2)
					`,
					clientId,
					createTime,
				))
			}

			if 0 < len(roles) {
				server.BatchInTx(clientSession.Ctx, tx, func(batch server.PgBatch) {
					for _, role := range roles {
						batch.Queue(
							`
							INSERT INTO network_client_role (
								client_id,
								role
							) VALUES ($1, $2)
							`,
							clientId,
							role,
						)
					}
				})
			}
			if registration != nil {
				registration.bindInTx(tx, clientSession, clientId, deviceId)
			}
			if admission.agentKeyId != nil {
				recordApiKeyClientInTx(clientSession.Ctx, tx, *admission.agentKeyId, clientSession.ByJwt.NetworkId, clientId)
			}

			// a failure here panics, which rolls back the client, its device
			// and its roles with the proxy
			if authClient.ProxyConfig != nil {
				proxyDeviceConfig := &ProxyDeviceConfig{
					ProxyDeviceConnection: ProxyDeviceConnection{
						ClientId: clientId,
					},
					LockSubnets:        proxyLockSubnets,
					InitialDeviceState: proxyCreateDeviceState,
					UniqueExit:         uniqueExitAssignment != nil,
					UniqueExitStrict:   uniqueExitAssignment != nil && uniqueExitPlan.replaceMode == UniqueExitReplaceStrict,
					// validated by the plans above; the proxy's device sets it
					// on every discovery it makes
					ExitClass:     authClient.ProxyConfig.ExitClass,
					LocationFixed: admission.proxyLocationFixed,
				}
				var err error
				proxyDeviceConfigJson, err = createProxyDeviceConfigInTx(clientSession.Ctx, tx, proxyDeviceConfig)
				server.Raise(err)
				proxyClient, err = createProxyClientInTx(
					clientSession.Ctx,
					tx,
					serverProxyConfig,
					proxyAliasHosts,
					proxyDeviceConfig.ProxyId,
					proxyDeviceConfig.ClientId,
					proxyDeviceConfig.InstanceId,
					proxyClientOptions,
				)
				server.Raise(err)
			}

			// creates at the same time can each find room in the count above,
			// so with its proxy written, a create counts the network's other
			// active proxies again under the network's cap lock, held to the end
			// of the tx (lockNetworkProxyClientLimitInTx). At the cap the
			// refusal is raised, which rolls back what this create wrote.
			if 0 < proxyLimit {
				lockNetworkProxyClientLimitInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId)
				otherProxyCount := countNetworkActiveProxyClientsInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, proxyClientCountBound(proxyLimit), clientId)
				if proxyClientLimitRecountedHook != nil {
					proxyClientLimitRecountedHook(clientSession.ByJwt.NetworkId, otherProxyCount)
				}
				if proxyClientLimitReached(proxyLimit, otherProxyCount) {
					proxyDeviceConfigJson = nil
					proxyClient = nil
					server.Raise(&proxyClientLimitRefusalError{
						refusal: proxyClientLimitRefusal(proxyLimit, isPro),
					})
				}
			}

			// re-derive Pro from the source of truth rather than copying the caller's
			// (possibly stale) jwt claim: a network that turned Pro after the caller's
			// token was minted would otherwise get a client token stamped Pro=false for
			// its 30-day lifetime. (The concurrent-client gate above already reads Pro
			// live for the same reason.)
			// preserve the root jwt's create time: derivative auth carries the
			// root lineage so expiring the root can expire everything derived
			// from it (see AuthCodeCreate)
			byJwtWithClientId := mintCredential
			byJwtWithClientId.ClientId = &clientId
			byJwtWithClientId.DeviceId = &deviceId
			byJwtWithClientId.Pro = isPro
			byJwtWithClientId.ClientLimitUpgrade = clientLimitUpgradeClaim(clientLimitOverride, isPro)
			byJwtWithClientId.Roles = roles
			byJwtWithClientId.Principal = principal
			// the marks the owner row holds, not the caller's own claims, which
			// Renew copied (owner decision 291)
			byJwtWithClientId.SetStrictExp(marks.strictExp)
			byJwtWithClientId.AdminRefused = marks.adminRefused
			byJwtWithClientId.DeclaresNoEgress = marks.declaresNoEgress
			byJwtWithClientId.EgressWindow = authClient.EgressWindow
			server.Raise(session.AssociateSessionClientInTx(clientSession.Ctx, tx, byJwtWithClientId, clientSession.ByJwt.ClientId == nil))
			byClientJwtSigned, mintErr := mint(clientSession.Ctx, tx, byJwtWithClientId)
			server.Raise(mintErr)
			authClientResult = &AuthNetworkClientResult{
				ByClientJwt:      &byClientJwtSigned,
				ClientId:         &clientId,
				AdminRefused:     marks.adminRefused,
				StrictExp:        marks.strictExp,
				DeclaresNoEgress: marks.declaresNoEgress,
				AclEnforcing:     marks.aclEnforcing,
				EgressWindow:     authClient.EgressWindow,
				ForwardOnly:      marks.forwardOnly,
				Close:            closeCapability,
			}
			if proxyClient != nil {
				authClientResult.ProxyConfigResult = &ProxyConfigResult{
					ProxyClient:    *proxyClient,
					OpenVpnProfile: proxyClient.createdOpenVpnProfile,
				}
				if !isPro {
					authClientResult.Plan = hostedProxies.newProxyPlan()
				}
				if uniqueExitAssignment != nil {
					authClientResult.ProxyConfigResult.Exit = proxyExitFromAssignmentInTx(
						clientSession.Ctx,
						tx,
						uniqueExitAssignment,
						uniqueExitPlan.replaceMode,
						uniqueExitPlan.exitClass,
					)
				}
			}
		}, registrationTxOptions...)
		leaveRegistrationGate()
		if uniqueExitPlan != nil && authClientResult != nil && authClientResult.Error != nil && authClientResult.Error.NoUniqueSupply {
			// the planned candidates went to concurrent creates
			countUniqueExitNoSupply(clientSession.Ctx, uniqueExitPlan.specs)
		}

		if validateParent && authClientError == nil && authClientResult != nil && authClientResult.Error == nil {
			// Optional cache refresh cannot turn a committed identity into a
			// failed mint. Version ordering still rejects older publications.
			server.HandleError(func() {
				storeProNetwork(clientSession.Ctx, clientSession.ByJwt.NetworkId, mintEntitlement)
			})
			if mintClientLimit != nil {
				networkClientLimitLocal.Put(clientSession.ByJwt.NetworkId, *mintClientLimit)
			}
		}

		// only redis is written after the commit. The identity cache, the proxy
		// device config mirror and the proxy hosts' wakeup are caches and a
		// wakeup over the committed rows (their readers fall back to postgres,
		// and the proxy hosts also poll), so a failure is logged and the call
		// still returns the client it committed.
		if authClientResult != nil && authClientResult.Error == nil {
			setClientIdentityCache(clientSession.Ctx, clientId, &ClientIdentity{
				Roles:     roles,
				Principal: principal,
			})

			if proxyClient != nil {
				// the next proxies list of the network lists the new proxy
				bumpNetworkProxyListRevision(clientSession.Ctx, clientSession.ByJwt.NetworkId)
				countProxyP2pOnlyMinimumCreated(proxyCreateDeviceState)
				if proxyClient.WgConfig != nil {
					countProxyWgConfigRequest(proxyWgConfigOpCreate, proxyClient.WgConfig.HasPresharedKey, proxyWgConfigResultOk)
				}
				if proxyClient.createdOpenVpnProfile != nil {
					countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultOk)
				}
				server.HandleError(func() {
					setProxyDeviceConfigMirror(clientSession.Ctx, proxyClient.ProxyId, proxyDeviceConfigJson, proxyDeviceConfigReadTime)
				})
				server.HandleError(func() {
					publishProxyClient(clientSession.Ctx, proxyClient)
				})
			}
		}
	} else {
		// note `ProxyConfig` is ignored in this case

		// roles and principal are assigned at creation and immutable after
		if 0 < len(authClient.Roles) || authClient.Principal != "" {
			authClientResult = &AuthNetworkClientResult{
				Error: &AuthNetworkClientError{
					Message: "Roles and principal are assigned at creation and cannot be changed.",
				},
			}
			return
		}
		// an enrollment reissues only the client its own earlier try minted
		if enrollment != nil && (enrollment.mintedClientId == nil || *enrollment.mintedClientId != *authClient.ClientId) {
			authClientError = errors.New("an enrollment reissues no other client")
			return
		}

		// Resolve durable-token entitlement before opening the transaction.
		// IsProFresh checks PostgreSQL and refreshes Redis, neither of which
		// may be nested under this transaction's checked-out connection.
		isPro := IsProFresh(clientSession.Ctx, &clientSession.ByJwt.NetworkId)
		_, clientLimitOverride := networkClientLimitOverride(clientSession.Ctx, clientSession.ByJwt.NetworkId)

		// important: must check `network_id = session network_id`
		server.Tx(clientSession.Ctx, func(tx server.PgTx) {
			server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, false))
			if enrollment != nil {
				// each try of the transaction decides again
				enrollment.authKey = nil
				enrollment.refusal = nil
			}
			refuseEnrollment := func(err error) {
				enrollment.refusal = err
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: networkEnrollAuthKeyInvalidMessage,
					},
				}
			}
			if err := session.ValidateByJwtStateInTx(clientSession.Ctx, tx, clientSession.ByJwt, false); err != nil {
				// as the mint's: an enrollment's credential is its key
				// creator's sign-in, whose end refuses the key
				if enrollment == nil || errors.Is(err, session.ErrAuthUnavailable) {
					server.Raise(err)
				}
				refuseEnrollment(ErrAuthKeyRefused)
				return
			}
			if err := lockProberShardClientAdmissionInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId); err != nil {
				authClientError = err
				return
			}
			if enrollment != nil {
				err := enrollment.stand(clientSession.Ctx, tx, clientSession.ByJwt)
				if errors.Is(err, ErrAuthKeyRefused) {
					refuseEnrollment(err)
					return
				}
				server.Raise(err)
			}
			// the client and its device are checked before either is written,
			// so a refusal writes nothing. The client row is still locked
			// before the device row. A client token reissues only its own
			// token and its children's (AUTHZ1.md); any other client answers
			// as a client that does not exist
			clientFound := false
			var deviceId *server.Id
			result, err := tx.Query(
				clientSession.Ctx,
				`
					SELECT device_id FROM network_client
					WHERE
						client_id = $1 AND
						network_id = $2 AND
						active = true AND
						(
							$3::uuid IS NULL OR
							client_id = $3 OR
							source_client_id = $3
						)
					FOR NO KEY UPDATE
				`,
				authClient.ClientId,
				clientSession.ByJwt.NetworkId,
				clientSession.ByJwt.ClientId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&deviceId))
					clientFound = true
				}
			})
			if !clientFound {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Client does not exist.",
					},
				}
				return
			}

			// a hosted proxy's own client gets no new token while its network
			// may not use it (hosted_proxy_plan.go); the proxy stays as it is
			if refusal := hostedProxyReissueRefusalInTx(
				clientSession.Ctx,
				tx,
				*authClient.ClientId,
				isPro || clientLimitOverride,
				server.NowUtc(),
			); refusal != nil {
				authClientResult = &AuthNetworkClientResult{Error: refusal}
				return
			}

			if deviceId == nil {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Client needs to be migrated (support@ur.io).",
					},
				}
				return
			}

			// the token follows the client's marks, whoever asks for it. They are
			// checked before anything is written, so a refusal writes nothing
			marks := readClientMarksInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, *authClient.ClientId)
			if requestedMarks.union(marks) != marks {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: clientMarksImmutableMessage,
					},
				}
				return
			}
			if message := refuseReissuedClientPublicKeyInTx(clientSession.Ctx, tx, authClient); message != "" {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: message,
					},
				}
				return
			}
			if clientSession.ByJwt.StrictExp {
				marks = marks.union(clientMarks{adminRefused: true, strictExp: true})
			}
			// an egress window's re-auth names it again only where its own row
			// is an egress window's (QD-1421)
			if authClient.EgressWindow && !egressWindowReissuable(marks, readClientIsChildInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, *authClient.ClientId)) {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: clientEgressWindowMessage,
					},
				}
				return
			}
			refuseLimitedSignInMarks(clientSession, marks)
			if message, code := refuseClientMarks(clientSession.ByJwt.NetworkId, marks, false); message != "" {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: message,
						Code:    code,
					},
				}
				return
			}

			// The device row is locked as the update would lock it, but its
			// spec is rewritten only when it changed. A client re-auths with
			// the same spec almost every time, and rewriting it anyway made a
			// new row version per re-auth.
			deviceFound := false
			deviceSpecChanged := false
			result, err = tx.Query(
				clientSession.Ctx,
				`
					SELECT device_spec IS DISTINCT FROM $2 FROM device
					WHERE device_id = $1
					FOR NO KEY UPDATE
				`,
				deviceId,
				authClient.DeviceSpec,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&deviceSpecChanged))
					deviceFound = true
				}
			})
			if !deviceFound {
				authClientResult = &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Device does not exist.",
					},
				}
				return
			}
			if deviceSpecChanged {
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
						UPDATE device
						SET
							device_spec = $2
						WHERE
							device_id = $1
					`,
					deviceId,
					authClient.DeviceSpec,
				))
			}

			server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`
					UPDATE network_client
					SET
						description = $3,
						auth_time = GREATEST(auth_time, $4)
					WHERE
						client_id = $1 AND
						network_id = $2 AND
						active = true
				`,
				authClient.ClientId,
				clientSession.ByJwt.NetworkId,
				authClient.Description,
				server.NowUtc(),
			))

			// the client jwt carries the client's stored identity
			var principal string
			roles := []string{}
			result, err = tx.Query(
				clientSession.Ctx,
				`
					SELECT principal FROM network_client
					WHERE client_id = $1
				`,
				authClient.ClientId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&principal))
				}
			})
			result, err = tx.Query(
				clientSession.Ctx,
				`
					SELECT role FROM network_client_role
					WHERE client_id = $1
					ORDER BY role
				`,
				authClient.ClientId,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var role string
					server.Raise(result.Scan(&role))
					roles = append(roles, role)
				}
			})

			// re-derive Pro from the source of truth rather than copying the caller's
			// (possibly stale) jwt claim — see the new-client branch above.
			// preserve the root jwt's create time (root lineage; see the
			// new-client branch above)
			byJwtWithClientId := mintCredential
			byJwtWithClientId.ClientId = authClient.ClientId
			byJwtWithClientId.DeviceId = deviceId
			byJwtWithClientId.Pro = isPro
			byJwtWithClientId.ClientLimitUpgrade = clientLimitUpgradeClaim(clientLimitOverride, isPro)
			byJwtWithClientId.Roles = roles
			byJwtWithClientId.Principal = principal
			// the marks the owner row holds (the new-client branch above)
			byJwtWithClientId.SetStrictExp(marks.strictExp)
			byJwtWithClientId.AdminRefused = marks.adminRefused
			byJwtWithClientId.DeclaresNoEgress = marks.declaresNoEgress
			byJwtWithClientId.EgressWindow = authClient.EgressWindow
			if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity || enrollment != nil {
				// an API key reissuing its client keeps the client's own
				// session rather than starting another (owner decision 1), and
				// so does an enrollment asked again: the answers of both its
				// tries hold, whichever the device hears
				server.Raise(session.ReuseClientSessionInTx(clientSession.Ctx, tx, byJwtWithClientId))
			}
			server.Raise(session.AssociateSessionClientInTx(clientSession.Ctx, tx, byJwtWithClientId, clientSession.ByJwt.ClientId == nil))
			byClientJwtSigned, mintErr := mint(clientSession.Ctx, tx, byJwtWithClientId)
			server.Raise(mintErr)
			closeCapability := ""
			if enrollment != nil && enrollment.authKey.Ephemeral {
				// the lost answer held the first
				closeCapability = replaceClientLeaseCapabilityInTx(clientSession.Ctx, tx, *authClient.ClientId, server.NowUtc())
			}
			authClientResult = &AuthNetworkClientResult{
				ByClientJwt:      &byClientJwtSigned,
				ClientId:         authClient.ClientId,
				AdminRefused:     marks.adminRefused,
				StrictExp:        marks.strictExp,
				DeclaresNoEgress: marks.declaresNoEgress,
				AclEnforcing:     marks.aclEnforcing,
				EgressWindow:     authClient.EgressWindow,
				ForwardOnly:      marks.forwardOnly,
				Close:            closeCapability,
			}
		}, server.TxReadCommitted)
	}

	return
}

// The session columns a new client row is inserted with: the session and
// lineage time its credential is minted on, which AssociateSessionClientInTx
// would otherwise write in an update of the new row, or none for a credential
// without a session.
func newClientSessionColumns(credential *session.ByJwt) (*server.Id, *time.Time) {
	if credential.SessionId == nil {
		return nil, nil
	}
	sessionId := *credential.SessionId
	createTime := credential.CreateTime
	return &sessionId, &createTime
}

// The kind a client mint registers a new session with: a hosted proxy's own
// session, a client an API key or an MCP identity created, else a lineage the
// creating credential carries (session.MintKind*).
func authClientMintKind(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) string {
	switch {
	case authClient.ProxyConfig != nil && authClient.ClientId == nil:
		return session.MintKindHostedProxy
	case clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity:
		return session.MintKindApiKeyClient
	default:
		return session.MintKindLegacy
	}
}

// A caller's explicit resolver is authoritative. Only an unset resolver may
// receive the SDK/Connect regional recommendation; unsupported countries keep
// the default resolver behavior in the device instead of storing an empty one.
func proxyDnsResolverSettings(configured *connect.DnsResolverSettings, countryCode string) *connect.DnsResolverSettings {
	if configured != nil {
		return configured
	}
	return connect.RegionalDnsResolverSettings(countryCode)
}

type RemoveNetworkClientArgs struct {
	ClientId server.Id `json:"client_id"`
	// On Community, a Signed SidecarRevoke, MemberRevoke or AuthorityProposal
	// carrying one, as its bytes were signed, in place of client_id
	// (network_client_remove_signed.go)
	Signed []byte `json:"signed,omitempty"`
	// Beside signed, the devices that the signer's verified log admits with the
	// removal in it: a sign-in that one of them lives on stays
	// (network_client_remove_sign_in.go). None of them, and it ends
	Admitted []server.Id `json:"admitted,omitempty"`
	// Beside signed, for a compromise: the devices that the signer's log parks
	// with it, which count as let in no more, and those that stand on
	// (sidecar_let_in_model.go)
	Cascade *sidecar.LetInCascade `json:"cascade,omitempty"`
	// Beside signed, for the device that has the network's own storage: the
	// device that goes on with it in its place
	// (network_client_remove_signed_storage.go)
	StorageTo *server.Id `json:"storage_to,omitempty"`
	// In a team, the removal of a client that isn't the caller's own, signed by
	// a device of the caller's (network_member_act_model.go)
	Statement []byte `json:"statement,omitempty"`
}

type RemoveNetworkClientResult struct {
	Error *RemoveNetworkClientError `json:"error,omitempty"`
}

type RemoveNetworkClientError struct {
	Message string `json:"message"`
	// a signed removal's refusal code (RemoveClientSignedCode*), or why a
	// team's statement isn't taken (NetworkMemberActCode*); none for client_id's
	Code string `json:"code,omitempty"`
	// for RemoveClientSignedCodeStorageTaken, the device that has the storage
	SuccessorId *server.Id `json:"successor_id,omitempty"`
}

// Read committed. Clients can send duplicate removals of one client that arrive
// together. A duplicate waits on the first removal's row lock and then locks
// the committed row. A repeatable read snapshot taken before the wait would
// instead fail the whole transaction ("could not serialize access due to
// concurrent update") and rerun it after a backoff. The transaction reads and
// writes only the rows it locks, so a fresh snapshot per statement observes
// nothing that a repeatable read snapshot would have hidden.
func RemoveNetworkClient(
	removeClient *RemoveNetworkClientArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientResult, error) {
	if 0 < len(removeClient.Signed) {
		// §7.10's Community paragraph: a signed revocation's removal
		return removeNetworkClientSigned(removeClient, clientSession)
	}
	var removeClientResult *RemoveNetworkClientResult
	var removeClientErr error

	// the removed client's own session is freed (session_cap.go)
	removeCtx := withSessionFreePath(clientSession.Ctx, session.SessionFreePathRemoveClient)
	// an agent key removes only the clients it opened (agent_key_client.go),
	// as it revokes only itself: never the network's other devices and
	// proxies. A key without a policy is the network's credential.
	agentKey := clientSession.ByJwt.ClientId == nil && agentKeySession(clientSession)
	// A wait for a row lock that ran past the main pool's bound (55P03,
	// server.PgLockTimeout) removed nothing, and the caller may try again as
	// soon as the holder finishes. It is returned rather than raised, so the
	// route answers it as every lock timeout that reaches a handler: 503 with
	// Retry-After (router.RaiseHttpError). Raised, it was an unexpected error
	// and a 500 (2026-12-11).
	func() {
		defer func() {
			if r := recover(); r != nil {
				if !server.IsLockTimeoutRefusal(r) {
					panic(r)
				}
				removeClientResult = nil
				removeClientErr = r.(error)
			}
		}()
		// important: must check `network_id = session network_id`
		server.Tx(clientSession.Ctx, func(tx server.PgTx) {
			var removed bool
			var err error
			if callerClientId := clientSession.ByJwt.ClientId; callerClientId != nil {
				// a client token removes only its own client and its children
				// (AUTHZ1.md); any other client answers as one that does not exist
				removed, err = deactivateOwnedNetworkClientInTx(
					removeCtx,
					tx,
					removeClient.ClientId,
					clientSession.ByJwt.NetworkId,
					*callerClientId,
				)
			} else if agentKey && !apiKeyOpenedClientInTx(removeCtx, tx, *clientSession.ApiKeyId, clientSession.ByJwt.NetworkId, removeClient.ClientId) {
				// another's client answers as one that does not exist
				removed = false
			} else {
				var rowCount int64
				rowCount, err = deactivateNetworkClientsInTx(
					removeCtx,
					tx,
					[]server.Id{removeClient.ClientId},
					clientSession.ByJwt.NetworkId,
				)
				removed = rowCount == 1
			}
			server.Raise(err)
			if !removed {
				removeClientResult = &RemoveNetworkClientResult{
					Error: &RemoveNetworkClientError{
						Message: "Client does not exist.",
					},
				}
				return
			}

			removeClientResult = &RemoveNetworkClientResult{}
		}, server.TxReadCommitted)
	}()

	if removeClientResult != nil && removeClientResult.Error == nil {
		if clientSession.ByJwt.ClientId == nil {
			// another device removed with the network credential: a user
			// freeing a slot (the apps' device list), the web manager or the
			// api. Logged so support can tell who removed a device.
			glog.Infof(
				"[nc]network %s removed client %s with its network credential (%s)\n",
				clientSession.ByJwt.NetworkId,
				removeClient.ClientId,
				clientSession.ClientInfo.DeviceType,
			)
		}
		// the removal committed whatever this does: a failure leaves the slot
		// to free when the registration expires, as before
		server.HandleError(func() {
			releaseRemovedClientSlot(clientSession.Ctx, clientSession.ByJwt.NetworkId, removeClient.ClientId)
		})
	}

	return removeClientResult, removeClientErr
}

// RetireProberNetworkClient completes an internal prober cleanup operation.
// A repeated cleanup of an owned inactive client succeeds without extending
// its deactivation timestamp. Public removal retains its existing timestamp
// refresh semantics. No in-memory minted set is required after reconstruction.
func RetireProberNetworkClient(
	removeClient *RemoveNetworkClientArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientResult, error) {
	var result *RemoveNetworkClientResult
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		matched, err := retireProberNetworkClientInTx(clientSession.Ctx, tx, removeClient.ClientId, clientSession.ByJwt.NetworkId)
		server.Raise(err)
		result = &RemoveNetworkClientResult{}
		if !matched {
			result.Error = &RemoveNetworkClientError{Message: "Client does not exist."}
		}
	}, server.TxReadCommitted)
	return result, nil
}

func retireProberNetworkClientInTx(ctx context.Context, tx server.PgTx, clientId, networkId server.Id) (bool, error) {
	var active bool
	err := tx.QueryRow(ctx, `SELECT active FROM network_client
		WHERE client_id=$1 AND network_id=$2 FOR UPDATE`, clientId, networkId).Scan(&active)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !active {
		return true, nil
	}
	count, err := deactivateLockedNetworkClientsInTx(withSessionFreePath(ctx, session.SessionFreePathProber), tx, []server.Id{clientId}, networkId)
	return count == 1, err
}

// matches the batch size `RemoveDisconnectedNetworkClients` already uses for
// bounded maintenance sweeps of this same table (see
// `RemoveDisconnectedNetworkClientsSettings.MarkTopLevelBatchCount` below):
// large enough to make a real dent per transaction, small enough that
// no single transaction runs long or holds locks for long.
const RemoveNetworkClientsBatchCount = 10000

func deactivateNetworkClientsInTx(
	ctx context.Context,
	tx server.PgTx,
	clientIds []server.Id,
	networkId server.Id,
) (int64, error) {
	orderedClientIds := slices.Clone(clientIds)
	slices.SortFunc(orderedClientIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	orderedClientIds = slices.Compact(orderedClientIds)

	// the descendant walk's device reads, before the clients are locked
	// (descendantPrewalk)
	prewalk, err := prewalkActiveDescendantsInTx(ctx, tx, orderedClientIds, networkId)
	if err != nil {
		return 0, err
	}

	lockedClientIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			/* network_client_deactivation_write_boundary */
			SELECT client_id
			FROM network_client
			WHERE
				client_id = ANY($1) AND
				network_id = $2
			ORDER BY client_id
			FOR UPDATE
		`,
		orderedClientIds,
		networkId,
	)
	if err != nil {
		return 0, err
	}
	defer result.Close()
	for result.Next() {
		var clientId server.Id
		if err := result.Scan(&clientId); err != nil {
			return 0, err
		}
		lockedClientIds = append(lockedClientIds, clientId)
	}
	if err := result.Err(); err != nil {
		return 0, err
	}
	if len(lockedClientIds) == 0 {
		return 0, nil
	}
	lockedCount, _, err := deactivatePrewalkedNetworkClientsCountedInTx(ctx, tx, lockedClientIds, networkId, prewalk)
	return lockedCount, err
}

// Deactivates the client only when it is the owner client itself or a child the
// owner created. Returns true when the client is the owner's and is inactive
// after the call, false when it is not the owner's.
//
// Deactivation is terminal, so an owned client that is already inactive is not
// written again: the client is deactivated exactly once, and duplicate removals
// keep its first deactivate_time. In a read committed transaction, a removal
// that waits on a concurrent removal's row lock reads the committed row, finds
// it inactive and writes nothing; when that removal rolls back, it reads the
// row still active and deactivates it. The owner predicate reads only columns
// that no statement updates, so evaluating it on the committed row matches
// exactly the client it matched before the wait.
//
// The same predicate is read first without the lock. A client that is not the
// owner's, or that is already inactive, is answered from it, and only an
// owned active client has its descendants read (descendantPrewalk) before it
// is locked.
func deactivateOwnedNetworkClientInTx(
	ctx context.Context,
	tx server.PgTx,
	clientId server.Id,
	networkId server.Id,
	ownerClientId server.Id,
) (bool, error) {
	readOwnedActive := func(lockClause string) (owned bool, active bool, err error) {
		err = tx.QueryRow(
			ctx,
			`
				SELECT active
				FROM network_client
				WHERE
					client_id = $1 AND
					network_id = $2 AND
					(client_id = $3 OR source_client_id = $3)
			`+lockClause,
			clientId,
			networkId,
			ownerClientId,
		).Scan(&active)
		if err == pgx.ErrNoRows {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		return true, active, nil
	}

	owned, active, err := readOwnedActive("")
	if err != nil || !owned {
		return false, err
	}
	if !active {
		return true, nil
	}
	// the descendant walk's device reads, before the client is locked
	// (descendantPrewalk)
	prewalk, err := prewalkActiveDescendantsInTx(ctx, tx, []server.Id{clientId}, networkId)
	if err != nil {
		return false, err
	}

	owned, active, err = readOwnedActive("FOR UPDATE")
	if err != nil || !owned {
		return false, err
	}
	if !active {
		return true, nil
	}
	rowCount, _, err := deactivatePrewalkedNetworkClientsCountedInTx(ctx, tx, []server.Id{clientId}, networkId, prewalk)
	return rowCount == 1, err
}

// The caller must hold FOR UPDATE on every client in this exact owned set.
// The clients' provide keys go in the same transaction: an inactive client is
// never a contract destination.
//
// The clients' active descendants are deactivated with them, and the count
// returned is of the caller's clients only. A derived client is retired with
// its parent's own credential (connect's ApiMultiClientGenerator, through
// localclient.Authority or /network/remove-client), and this deactivation
// revokes that credential, so nothing else retires a descendant it leaves
// active: it would stay active until the child reap, a client window after its
// own last auth. A removed hosted proxy left its windows that way, by the
// hundreds of thousands in a network that churned proxies (2026-11-05), which
// also kept them from the retired hosted reap, which reaps retired ones only.
func deactivateLockedNetworkClientsInTx(ctx context.Context, tx server.PgTx, lockedClientIds []server.Id, networkId server.Id) (int64, error) {
	lockedCount, _, err := deactivateLockedNetworkClientsCountedInTx(ctx, tx, lockedClientIds, networkId)
	return lockedCount, err
}

// deactivateLockedNetworkClientsInTx that also counts every client it
// deactivated, the caller's and their active descendants.
func deactivateLockedNetworkClientsCountedInTx(ctx context.Context, tx server.PgTx, lockedClientIds []server.Id, networkId server.Id) (lockedCount int64, deactivatedCount int64, returnErr error) {
	return deactivatePrewalkedNetworkClientsCountedInTx(ctx, tx, lockedClientIds, networkId, nil)
}

// deactivateLockedNetworkClientsCountedInTx for clients whose descendants the
// caller read before it locked them (prewalkActiveDescendantsInTx). A nil
// prewalk reads every parent's device under the lock.
func deactivatePrewalkedNetworkClientsCountedInTx(ctx context.Context, tx server.PgTx, lockedClientIds []server.Id, networkId server.Id, prewalk *descendantPrewalk) (lockedCount int64, deactivatedCount int64, returnErr error) {
	if len(lockedClientIds) == 0 {
		return 0, 0, nil
	}

	// Locks the clients' active descendants, one generation at a time, each in
	// client id order after the generation above it. A descendant already among
	// the caller's clients is not returned again. A generation is read from each
	// parent's device, only the clients minted since the parent
	// (readActiveChildClientIdsInTx), or since the prewalk for a parent it read,
	// and then locked by primary key. A parent without a device has no
	// descendants this finds, and those stay to the child reap. The walk stops
	// at session.ClientAncestryDepthLimit generations.
	lockActiveDescendants := func() ([]server.Id, error) {
		seenClientIds := map[server.Id]bool{}
		for _, clientId := range lockedClientIds {
			seenClientIds[clientId] = true
		}
		descendantClientIds := []server.Id{}
		parentClientIds := lockedClientIds
		for depth := 0; depth < session.ClientAncestryDepthLimit && 0 < len(parentClientIds); depth += 1 {
			childClientIds, err := readActiveChildClientIdsInTx(ctx, tx, parentClientIds, networkId, prewalk)
			if err != nil {
				return nil, err
			}
			unseenClientIds := []server.Id{}
			for _, clientId := range childClientIds {
				if !seenClientIds[clientId] {
					seenClientIds[clientId] = true
					unseenClientIds = append(unseenClientIds, clientId)
				}
			}
			if len(unseenClientIds) == 0 {
				break
			}
			generationClientIds, err := lockActiveNetworkClientsInTx(ctx, tx, unseenClientIds, networkId)
			if err != nil {
				return nil, err
			}
			// a session cleanup spares descendants bound to other sessions
			generationClientIds, err = sessionCleanupDescendantsInTx(ctx, tx, generationClientIds)
			if err != nil {
				return nil, err
			}
			descendantClientIds = append(descendantClientIds, generationClientIds...)
			parentClientIds = generationClientIds
		}
		return descendantClientIds, nil
	}
	descendantClientIds, err := lockActiveDescendants()
	if err != nil {
		return 0, 0, err
	}
	deactivatedClientIds := append(slices.Clone(lockedClientIds), descendantClientIds...)

	// The revocation records refuse these clients before the deactivation can
	// commit; a failed write fails the deactivation (revocation_record.go).
	if err := session.RevokeClientRecordsInTx(ctx, tx, networkId, deactivatedClientIds); err != nil {
		return 0, 0, err
	}

	// Read the primary database clock in the UPDATE only after every target row
	// is locked. A concurrent contract holding FOR SHARE must remain ordered
	// before this deactivation in both database state and recorded time, even
	// when the two API calls run on hosts whose application clocks differ.
	result, err := tx.Query(
		ctx,
		`
			WITH lifecycle_clock AS MATERIALIZED (
				SELECT clock_timestamp() AT TIME ZONE 'UTC' AS deactivate_time
			)
			UPDATE network_client
			SET
				active = false,
				deactivate_time = lifecycle_clock.deactivate_time
			FROM lifecycle_clock
			WHERE
				network_client.client_id = ANY($1) AND
				network_client.network_id = $2
			RETURNING network_client.client_id, network_client.session_id
		`,
		deactivatedClientIds,
		networkId,
	)
	if err != nil {
		return 0, 0, err
	}
	lockedClientIdSet := map[server.Id]bool{}
	for _, clientId := range lockedClientIds {
		lockedClientIdSet[clientId] = true
	}
	boundSessionIds := []server.Id{}
	for result.Next() {
		var clientId server.Id
		var sessionId *server.Id
		if err := result.Scan(&clientId, &sessionId); err != nil {
			result.Close()
			return 0, 0, err
		}
		deactivatedCount += 1
		if lockedClientIdSet[clientId] {
			lockedCount += 1
		}
		if sessionId != nil {
			boundSessionIds = append(boundSessionIds, *sessionId)
		}
	}
	result.Close()
	if err := result.Err(); err != nil {
		return 0, 0, err
	}
	if err := removeDeactivatedProvideKeysInTx(ctx, tx, deactivatedClientIds); err != nil {
		return 0, 0, err
	}
	// a removed client frees its own session (session_cap.go)
	if err := queueClientSessionFreeInTx(ctx, tx, map[server.Id][]server.Id{networkId: boundSessionIds}); err != nil {
		return 0, 0, err
	}
	// §7.10's removal effects end in this write too, rev/ objects owed among
	// them (sidecar_removal_model.go), for the reason ctx carries: removed, or
	// a reap's deactivated (network_client_lease_model.go)
	removal := NewClientRemoval(networkId, deactivatedClientIds, removalReasonOf(ctx), server.NowUtc())
	if err := ApplyRemovalEffectsInTx(ctx, tx, removal); err != nil {
		return 0, 0, err
	}
	// the connect and proxy processes close what they hold of the clients, and
	// the clients' counterparties close their contracts (CLIENTCLOSE.md). The
	// connect processes are the ones the clients are connected to now.
	processChannels, err := clientRemovedProcessChannelsInTx(ctx, tx, deactivatedClientIds)
	if err != nil {
		return 0, 0, err
	}
	addClientsRemovedPostCommit(ctx, tx, deactivatedClientIds, processChannels)
	// a removed sidecar gives its place among the connected sidecars back
	addSidecarClientsRemovedPostCommit(ctx, tx, networkId, deactivatedClientIds)
	return lockedCount, deactivatedCount, nil
}

// A child is minted (AuthNetworkClient) by a request that names its parent's
// committed id, and its client id is a server.NewId of that request, which
// leads with the minting host's wall clock in milliseconds. So a child sorts at
// or after its parent's create time and its parent's id, less how far the
// child's host clock is behind the parent's. The descendant walk reads a
// parent's device from there on, tolerating this much clock difference. A
// child minted on a host further behind is not found, and stays active until
// the child reap, as every child did before the walk.
const descendantMintClockSkew = 10 * time.Minute

// The millisecond prefix server.NewId writes into an id.
func idMintMillis(id server.Id) int64 {
	return int64(id[0])<<40 |
		int64(id[1])<<32 |
		int64(id[2])<<24 |
		int64(id[3])<<16 |
		int64(id[4])<<8 |
		int64(id[5])
}

// The least client id a child of the parent can have: the earlier of the
// parent's id time and create time, less descendantMintClockSkew, as an id
// prefix with no entropy. The earlier of the two holds when either is not what
// NewId and the mint wrote. The zero id bounds nothing.
func descendantMinClientId(parentClientId server.Id, parentCreateTime time.Time) server.Id {
	return mintMillisClientId(min(idMintMillis(parentClientId), parentCreateTime.UnixMilli()) - descendantMintClockSkew.Milliseconds())
}

// The id prefix of the millisecond, with no entropy: the least id server.NewId
// writes in it. The zero id for a millisecond at or before the epoch.
func mintMillisClientId(ms int64) server.Id {
	var clientId server.Id
	if ms <= 0 {
		return clientId
	}
	clientId[0] = byte(ms >> 40)
	clientId[1] = byte(ms >> 32)
	clientId[2] = byte(ms >> 24)
	clientId[3] = byte(ms >> 16)
	clientId[4] = byte(ms >> 8)
	clientId[5] = byte(ms)
	return clientId
}

// The clients' active descendants, read before the clients are locked
// (prewalkActiveDescendantsInTx), for the walk under the lock to complete
// (deactivatePrewalkedNetworkClientsCountedInTx).
//
// A parent's children are read from the parent's own mint on
// (readActiveChildrenByParentInTx), so the read grows with every active child
// the parent minted since, and without the active child index with every
// client its device minted since. One network's device minted about 9,000
// child clients an hour on 2026-12-11, and removing one of them a day old read
// some 200,000 of its rows, 1.6 s at the median of the slow reads and up to
// 14 s. The removal held the client's row (FOR UPDATE) through that read, and
// a second removal of the same client waited behind it past the main pool's
// lock bound (server.PgLockTimeout): 34 such waits on 2026-12-11 and 12, each
// behind this read, and POST /network/remove-client answered them 500. A child
// mint (FOR KEY SHARE) or a contract (FOR SHARE) of the client waits the same.
//
// The prewalk reads the same children with no lock. Under the lock, the walk
// reads a prewalked parent's children only from floorClientId on, the prewalk's
// start less descendantMintClockSkew: a child that commits after the prewalk
// read was minted after the prewalk started, less how long its mint ran and
// how far its host's clock is behind, as descendantMinClientId tolerates for
// a child and its parent. It adds the children the prewalk read, and locks
// them as active ones are, so one deactivated since is passed over.
//
// A parent minted within descendantMintClockSkew of the prewalk is not
// prewalked: from the floor on is nearly all of its read, which the walk
// under the lock reads whole, as before, rather than twice.
type descendantPrewalk struct {
	floorClientId server.Id
	// the active children of each parent the prewalk read; a parent it read
	// and found none of maps to none
	children map[server.Id][]server.Id
}

// Reads the clients' active descendants, a generation at a time, with no
// lock, as the walk under the lock would (descendantPrewalk). The clients
// need not be locked or active.
func prewalkActiveDescendantsInTx(ctx context.Context, tx server.PgTx, clientIds []server.Id, networkId server.Id) (*descendantPrewalk, error) {
	startMillis := server.NowUtc().UnixMilli()
	prewalk := &descendantPrewalk{
		floorClientId: mintMillisClientId(startMillis - descendantMintClockSkew.Milliseconds()),
		children:      map[server.Id][]server.Id{},
	}
	// the least child bound of a parent minted descendantMintClockSkew before
	// the prewalk
	youngMinChildClientId := mintMillisClientId(startMillis - 2*descendantMintClockSkew.Milliseconds())
	children, err := walkActiveDescendantsInTx(ctx, tx, clientIds, networkId, func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool) {
		return minChildClientId, minChildClientId.Cmp(youngMinChildClientId) < 0
	})
	if err != nil {
		return nil, err
	}
	prewalk.children = children
	return prewalk, nil
}

// The clients' active descendants, by parent, each parent's children read from
// readFrom's bound on (readActiveChildrenByParentInTx), with no lock. A parent
// that was read and has none maps to none.
func walkActiveDescendantsInTx(
	ctx context.Context,
	tx server.PgTx,
	clientIds []server.Id,
	networkId server.Id,
	readFrom func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool),
) (map[server.Id][]server.Id, error) {
	children := map[server.Id][]server.Id{}
	seenClientIds := map[server.Id]bool{}
	parentClientIds := []server.Id{}
	for _, clientId := range clientIds {
		if !seenClientIds[clientId] {
			seenClientIds[clientId] = true
			parentClientIds = append(parentClientIds, clientId)
		}
	}
	for depth := 0; depth < session.ClientAncestryDepthLimit && 0 < len(parentClientIds); depth += 1 {
		childClientIdsByParent, readParentClientIds, err := readActiveChildrenByParentInTx(ctx, tx, parentClientIds, networkId, readFrom)
		if err != nil {
			return nil, err
		}
		nextParentClientIds := []server.Id{}
		for _, parentClientId := range readParentClientIds {
			childClientIds := childClientIdsByParent[parentClientId]
			children[parentClientId] = childClientIds
			for _, clientId := range childClientIds {
				if !seenClientIds[clientId] {
					seenClientIds[clientId] = true
					nextParentClientIds = append(nextParentClientIds, clientId)
				}
			}
		}
		parentClientIds = nextParentClientIds
	}
	return children, nil
}

// Testing_DescendantWalkDeviceRead, when set, runs after each children read of
// the descendant walk (readActiveChildrenByParentInTx), the prewalk's and the
// walk's under the lock. It exists so a test can hold a removal at that read
// while another removal of the client runs. Test only, and never set in
// production.
var Testing_DescendantWalkDeviceRead func(ctx context.Context)

// The active children of the parents in the network, unlocked, by parent, and
// the parents whose children were read. Under the parents' lock (FOR UPDATE),
// which conflicts with the FOR KEY SHARE a child mint holds on its source
// until it commits, every child of theirs committed before this read's
// snapshot. Without it, a prewalk's read is completed under the lock
// (descendantPrewalk).
//
// A parent's children are its active clients on its device, a child copying
// its parent's device (AuthNetworkClient), in the network, from the id readFrom
// gives for the parent's descendantMinClientId on; readFrom may also leave a
// parent unread. They are read through network_client's active child index
// (server db_network_client_active_child_index.go), each parent's active
// children and nothing else, however many clients its device has minted.
// Nearly every parent the walk sees is a retired window with no children, and
// a hosted proxy's device holds every window it minted, active or retired and
// kept for the reap: a read of the device grew with that history (2026-11-06,
// edge-2 saturated; 2026-12-18, a device of about 200,000 rows read three times
// in each cleanup transaction of a revocation). Until the index is built and
// valid, as before its migration or while it is built, the same children are
// read from the parents' devices (readActiveChildrenFromDevicesInTx).
func readActiveChildrenByParentInTx(
	ctx context.Context,
	tx server.PgTx,
	parentClientIds []server.Id,
	networkId server.Id,
	readFrom func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool),
) (childClientIdsByParent map[server.Id][]server.Id, readParentClientIds []server.Id, returnErr error) {
	boundDeviceIds := []server.Id{}
	minChildClientIds := []server.Id{}
	childIndexUsable := false
	result, err := tx.Query(
		ctx,
		`
			SELECT
				network_client.client_id,
				network_client.device_id,
				network_client.create_time,
				child_index.usable
			FROM network_client
			CROSS JOIN (
				SELECT EXISTS (
					SELECT 1
					FROM pg_index
					WHERE
						pg_index.indexrelid = to_regclass('public.network_client_active_child_source_client_id') AND
						pg_index.indrelid = to_regclass('public.network_client') AND
						pg_index.indisvalid AND
						pg_index.indisready AND
						pg_index.indislive
				) AS usable
			) AS child_index
			WHERE
				network_client.client_id = ANY($1) AND
				network_client.network_id = $2 AND
				network_client.device_id IS NOT NULL
		`,
		parentClientIds,
		networkId,
	)
	if err != nil {
		return nil, nil, err
	}
	for result.Next() {
		var parentClientId server.Id
		var deviceId server.Id
		var createTime time.Time
		if err := result.Scan(&parentClientId, &deviceId, &createTime, &childIndexUsable); err != nil {
			result.Close()
			return nil, nil, err
		}
		minChildClientId, read := readFrom(parentClientId, descendantMinClientId(parentClientId, createTime))
		if !read {
			continue
		}
		readParentClientIds = append(readParentClientIds, parentClientId)
		boundDeviceIds = append(boundDeviceIds, deviceId)
		minChildClientIds = append(minChildClientIds, minChildClientId)
	}
	result.Close()
	if err := result.Err(); err != nil {
		return nil, nil, err
	}
	if len(readParentClientIds) == 0 {
		return nil, nil, nil
	}

	if childIndexUsable {
		childClientIdsByParent, err = readActiveChildrenThroughIndexInTx(ctx, tx, networkId, readParentClientIds, boundDeviceIds, minChildClientIds)
	} else {
		childClientIdsByParent, err = readActiveChildrenFromDevicesInTx(ctx, tx, networkId, readParentClientIds, boundDeviceIds, minChildClientIds)
	}
	if err != nil {
		return nil, nil, err
	}
	if Testing_DescendantWalkDeviceRead != nil {
		Testing_DescendantWalkDeviceRead(ctx)
	}
	return childClientIdsByParent, readParentClientIds, nil
}

// Each parent's active children through the active child index: one range of
// the index for each parent, its active children from its bound on. OFFSET 0
// keeps the device and network conditions out of that read, so it can only be
// that range: with the device's condition beside it, network_client_device_id
// would serve it and read the device's history again. The children kept are
// those a read of the parent's device finds: on the parent's device, in the
// network.
func readActiveChildrenThroughIndexInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	parentClientIds []server.Id,
	deviceIds []server.Id,
	minChildClientIds []server.Id,
) (map[server.Id][]server.Id, error) {
	result, err := tx.Query(
		ctx,
		`
			SELECT parent.client_id, child.client_id
			FROM unnest($1::uuid[], $2::uuid[], $3::uuid[]) AS parent(client_id, device_id, min_child_client_id)
			CROSS JOIN LATERAL (
				SELECT
					network_client.client_id,
					network_client.device_id,
					network_client.network_id
				FROM network_client
				WHERE
					network_client.source_client_id = parent.client_id AND
					network_client.active AND
					network_client.client_id >= parent.min_child_client_id
				OFFSET 0
			) AS child
			WHERE
				child.device_id = parent.device_id AND
				child.network_id = $4
		`,
		parentClientIds,
		deviceIds,
		minChildClientIds,
		networkId,
	)
	if err != nil {
		return nil, err
	}
	return scanChildClientIdsByParent(result)
}

// Each parent's active children from its device, without the active child
// index, from network_client_device_id: the parent's device from the parent's
// bound on. Parents that share a device read it once, from the least of their
// bounds, and each child read is kept only for its own parent, on its parent's
// device, from its parent's bound on: the children are those a read per parent
// finds. A read per parent read a device once for every parent on it. On
// 2026-12-18 a revocation's cleanup chose 16 legacy children of one root on a
// device of about 24,000 clients, and each cleanup transaction read that
// device 48 times, past the maintenance stage's budget on every pass.
// MATERIALIZED keeps the device reads to one evaluation, whatever order the
// join with the parents takes. OFFSET 0 keeps the other conditions out of the
// device read, so it can only be that range: a hash join, or the network's
// active range, reads clients of every device in the network.
func readActiveChildrenFromDevicesInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	parentClientIds []server.Id,
	deviceIds []server.Id,
	minChildClientIds []server.Id,
) (map[server.Id][]server.Id, error) {
	deviceMinChildClientIds := map[server.Id]server.Id{}
	readDeviceIds := []server.Id{}
	for i, deviceId := range deviceIds {
		minChildClientId := minChildClientIds[i]
		if deviceMinChildClientId, ok := deviceMinChildClientIds[deviceId]; !ok {
			readDeviceIds = append(readDeviceIds, deviceId)
			deviceMinChildClientIds[deviceId] = minChildClientId
		} else if minChildClientId.Cmp(deviceMinChildClientId) < 0 {
			deviceMinChildClientIds[deviceId] = minChildClientId
		}
	}
	readMinChildClientIds := make([]server.Id, len(readDeviceIds))
	for i, deviceId := range readDeviceIds {
		readMinChildClientIds[i] = deviceMinChildClientIds[deviceId]
	}

	result, err := tx.Query(
		ctx,
		`
			WITH device_client AS MATERIALIZED (
				SELECT
					read_client.device_id,
					read_client.source_client_id,
					read_client.client_id
				FROM unnest($1::uuid[], $2::uuid[]) AS device(device_id, min_child_client_id)
				CROSS JOIN LATERAL (
					SELECT
						network_client.client_id,
						network_client.device_id,
						network_client.source_client_id,
						network_client.network_id,
						network_client.active
					FROM network_client
					WHERE
						network_client.device_id = device.device_id AND
						network_client.client_id >= device.min_child_client_id
					OFFSET 0
				) AS read_client
				WHERE
					read_client.source_client_id IS NOT NULL AND
					read_client.network_id = $3 AND
					read_client.active
			)
			SELECT parent.client_id, device_client.client_id
			FROM device_client
			INNER JOIN unnest($4::uuid[], $5::uuid[], $6::uuid[]) AS parent(client_id, device_id, min_child_client_id) ON
				parent.client_id = device_client.source_client_id AND
				parent.device_id = device_client.device_id
			WHERE device_client.client_id >= parent.min_child_client_id
		`,
		readDeviceIds,
		readMinChildClientIds,
		networkId,
		parentClientIds,
		deviceIds,
		minChildClientIds,
	)
	if err != nil {
		return nil, err
	}
	return scanChildClientIdsByParent(result)
}

// The (parent, child) rows of a children read, by parent. Closes the result.
func scanChildClientIdsByParent(result pgx.Rows) (map[server.Id][]server.Id, error) {
	defer result.Close()
	childClientIdsByParent := map[server.Id][]server.Id{}
	for result.Next() {
		var parentClientId server.Id
		var clientId server.Id
		if err := result.Scan(&parentClientId, &clientId); err != nil {
			return nil, err
		}
		childClientIdsByParent[parentClientId] = append(childClientIdsByParent[parentClientId], clientId)
	}
	if err := result.Err(); err != nil {
		return nil, err
	}
	return childClientIdsByParent, nil
}

// The active children of the parents in the network, unlocked: those read
// from the parents' devices (readActiveChildrenByParentInTx), each prewalked
// parent's from the prewalk's floor on, and those the prewalk read.
func readActiveChildClientIdsInTx(ctx context.Context, tx server.PgTx, parentClientIds []server.Id, networkId server.Id, prewalk *descendantPrewalk) ([]server.Id, error) {
	readFrom := func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool) {
		if prewalk != nil {
			if _, prewalked := prewalk.children[parentClientId]; prewalked && minChildClientId.Cmp(prewalk.floorClientId) < 0 {
				return prewalk.floorClientId, true
			}
		}
		return minChildClientId, true
	}
	childClientIdsByParent, _, err := readActiveChildrenByParentInTx(ctx, tx, parentClientIds, networkId, readFrom)
	if err != nil {
		return nil, err
	}
	seenClientIds := map[server.Id]bool{}
	childClientIds := []server.Id{}
	add := func(clientIds []server.Id) {
		for _, clientId := range clientIds {
			if !seenClientIds[clientId] {
				seenClientIds[clientId] = true
				childClientIds = append(childClientIds, clientId)
			}
		}
	}
	for _, parentClientId := range parentClientIds {
		add(childClientIdsByParent[parentClientId])
		if prewalk != nil {
			add(prewalk.children[parentClientId])
		}
	}
	return childClientIds, nil
}

// Locks the clients of the network that are still active, in client id order,
// and returns them. A client deactivated since it was read is passed over.
func lockActiveNetworkClientsInTx(ctx context.Context, tx server.PgTx, clientIds []server.Id, networkId server.Id) ([]server.Id, error) {
	lockedClientIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT client_id
			FROM network_client
			WHERE
				client_id = ANY($1) AND
				network_id = $2 AND
				active = true
			ORDER BY client_id
			FOR UPDATE
		`,
		clientIds,
		networkId,
	)
	if err != nil {
		return nil, err
	}
	for result.Next() {
		var clientId server.Id
		if err := result.Scan(&clientId); err != nil {
			result.Close()
			return nil, err
		}
		lockedClientIds = append(lockedClientIds, clientId)
	}
	result.Close()
	if err := result.Err(); err != nil {
		return nil, err
	}
	return lockedClientIds, nil
}

// Deletes the provide keys of clients this transaction deactivates, and their
// Redis mirrors after the commit, as the other removals do (see
// `refillProvideMirror`). The row lock orders a racing provide: `SetProvide`
// locks the client row before it writes, so it commits before this delete or
// finds the client inactive. A mirror whose post is lost, or that a raw
// transaction cannot post, stays until its ttl or the client's hard delete
// (removeReapedClientRedisState).
func removeDeactivatedProvideKeysInTx(ctx context.Context, tx server.PgTx, clientIds []server.Id) error {
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM provide_key USING network_client
			WHERE provide_key.client_id = ANY($1)
			AND network_client.client_id = provide_key.client_id
			RETURNING provide_key.client_id, network_client.network_id
		`,
		clientIds,
	)
	if err != nil {
		return err
	}
	removedClientIdNetworkIds := map[server.Id]server.Id{}
	for result.Next() {
		var clientId, networkId server.Id
		if err := result.Scan(&clientId, &networkId); err != nil {
			result.Close()
			return err
		}
		removedClientIdNetworkIds[clientId] = networkId
	}
	result.Close()
	if err := result.Err(); err != nil {
		return err
	}
	if 0 < len(removedClientIdNetworkIds) {
		mirrorClientIds := slices.Collect(maps.Keys(removedClientIdNetworkIds))
		server.AddTxPostCommit(tx, "provide_mirror_deactivation/"+server.NewId().String(), func() any {
			removeProvideMirrors(ctx, mirrorClientIds)
			peerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
			defer cancel()
			for clientId, networkId := range removedClientIdNetworkIds {
				updateNetworkPeerProvideModes(peerCtx, networkId, clientId, nil)
			}
			return nil
		})
	}
	return nil
}

// Deletes every provide mirror key of the clients: the mode list and the
// secret of each mode. Best effort and bounded on its own clock, so it also
// runs after the caller canceled; a key it misses expires with its ttl.
func removeProvideMirrors(ctx context.Context, clientIds []server.Id) {
	mirrorCtx, mirrorCancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
	defer mirrorCancel()
	server.HandleError(func() {
		forEachReapedClientRedisChunk(clientIds, func(chunk []server.Id) {
			server.Redis(mirrorCtx, func(r server.RedisClient) {
				// each client's keys share its {pm_<clientId>} hash tag, so one
				// DEL per client stays in one slot
				_, err := r.Pipelined(mirrorCtx, func(pipe redis.Pipeliner) error {
					for _, clientId := range chunk {
						pipe.Del(mirrorCtx, provideMirrorInvalidationKeys(clientId)...)
					}
					return nil
				})
				server.Raise(err)
			})
		})
	})
}

func removeNetworkClientsBatchExec(ctx context.Context, tx server.PgTx, clientIds []server.Id, networkId server.Id) {
	_, err := deactivateNetworkClientsInTx(withSessionFreePath(ctx, session.SessionFreePathRemoveClients), tx, clientIds, networkId)
	server.Raise(err)
}

type RemoveNetworkClientsBatchArgs struct {
	ClientIds []server.Id `json:"client_ids"`
}

type RemoveNetworkClientsBatchResult struct{}

// RemoveNetworkClientsBatch deactivates up to RemoveNetworkClientsBatchCount
// clients in a single transaction on the regular request pool. Callers with
// more ids than that should go through RemoveNetworkClients, which routes
// large requests to the background task instead of calling this directly.
// TxReadCommitted matches RemoveDisconnectedNetworkClients's isolation level
// for this same table, avoiding serialization-failure panics under
// concurrent overlapping updates that the pool's default isolation would risk.
func RemoveNetworkClientsBatch(
	removeClients *RemoveNetworkClientsBatchArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientsBatchResult, error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		removeNetworkClientsBatchExec(clientSession.Ctx, tx, removeClients.ClientIds, clientSession.ByJwt.NetworkId)
	}, server.TxReadCommitted, server.TxLockTimeout(removeNetworkClientsBatchLockTimeout))
	return &RemoveNetworkClientsBatchResult{}, nil
}

// A batch locks up to thousands of client rows in one transaction, any of
// which an in-flight contract may share-lock, so the main pool's 2 s bound
// per wait would fail most large batches on a busy network. One caller's
// batch is one transaction, so the longer wait pins at most one server.
const removeNetworkClientsBatchLockTimeout = 10 * time.Second

// outer sanity bound on a single request's payload, not a realistic
// operating limit (the known real-world case is ~400k-1M): guards against an
// unbounded/malformed request forcing an arbitrarily large synchronous
// json.Marshal + single-row task args_json write in RemoveNetworkClients, and
// against an unbounded in-memory slice being held for the life of a task.
// At 1M ids (~38 bytes per id as JSON ≈ 38MB in pending_task.args_json) this
// is already well into the large-payload range; the previous 2M cap was
// lowered because ~75MB per row was too costly for the task queue.
const MaxRemoveNetworkClientsCount = 1000000

type RemoveNetworkClientsArgs struct {
	ClientIds []server.Id `json:"client_ids"`
	// as RemoveNetworkClientArgs's, about all of client_ids
	Statement []byte `json:"statement,omitempty"`
}

type RemoveNetworkClientsResult struct {
	// true if the request was handed off to the background task instead of
	// being applied synchronously; deactivation is not yet guaranteed
	// complete when this is true
	Scheduled bool `json:"scheduled,omitempty"`
	// set whenever Scheduled is true: the start of the hourly bucket this
	// request was reserved against. Equal to (or a few moments before) the
	// current time when there was room in the current hour; a future time
	// when the deployment-wide hourly budget was full and this request was
	// queued for a later hour instead of being rejected.
	ScheduledFor *time.Time `json:"scheduled_for,omitempty"`
	// true if a background bulk-delete run for this network was already in
	// progress, so this request's ids were NOT scheduled; the caller should
	// wait for the in-progress run to finish and retry
	AlreadyInProgress bool `json:"already_in_progress,omitempty"`
	// true if the deployment-wide cap on concurrent background bulk-delete
	// runs (MaxConcurrentBulkClientRemovalRuns) was already reached, so this
	// request's ids were NOT scheduled; the caller should retry later
	TooManyConcurrentRuns bool `json:"too_many_concurrent_runs,omitempty"`
	// why a team's statement isn't taken: nothing was removed
	Error *RemoveNetworkClientError `json:"error,omitempty"`
}

// MaxConcurrentBulkClientRemovalRuns caps how many networks may have a
// background bulk-delete run (RemoveNetworkClientsTask) in flight or queued
// at the same time, across the whole deployment. Each network's own run is
// already serialized by runNetworkClientsTaskKey; this adds a deployment-wide
// ceiling so many networks triggering large bulk-deletes at once can't all
// load the task queue/database simultaneously. This is a starting value, not
// a measured hard limit -- tune it against real background-task headroom.
const MaxConcurrentBulkClientRemovalRuns = 10

// runNetworkClientsTaskKey is the run_once key scoping "one background
// bulk-delete run per network at a time". It's shared between the initial
// schedule in RemoveNetworkClients and the continuation reschedule in
// RemoveNetworkClientsTaskPost, so the key stays held for the full duration
// of a (possibly multi-invocation) run, not just its first invocation.
func runNetworkClientsTaskKey(networkId server.Id) *task.RunOnceOption {
	return task.RunOnce("model.RemoveNetworkClientsTask", networkId)
}

// RemoveNetworkClients deactivates the given clients, scoped to the caller's
// network. A request is applied synchronously, in one transaction, only if
// it's small (at most RemoveNetworkClientsBatchCount) AND the deployment-wide
// hourly budget has room for it right now. Otherwise it's handed off to
// RemoveNetworkClientsTask, a background task: either because it's large
// enough to need batching regardless, or because the current hour's budget
// is full and it has to wait for a later hour's -- see
// ReserveBulkClientRemovalSlot. Either way, a single call can clear a
// network with hundreds of thousands (or millions) of offline clients
// without holding a long-running transaction on the request path or forcing
// the caller to chunk the request themselves.
func RemoveNetworkClients(
	removeClients *RemoveNetworkClientsArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientsResult, error) {
	if len(removeClients.ClientIds) == 0 {
		return &RemoveNetworkClientsResult{}, nil
	}

	// deduplicate client ids in the input — duplicates in the same request
	// would otherwise cause repeated updates on the same row in one batch
	clientIds := make([]server.Id, 0, len(removeClients.ClientIds))
	seen := make(map[server.Id]struct{}, len(removeClients.ClientIds))
	for _, id := range removeClients.ClientIds {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			clientIds = append(clientIds, id)
		}
	}

	if MaxRemoveNetworkClientsCount < len(clientIds) {
		return nil, fmt.Errorf("400 Too many client ids (max %d).", MaxRemoveNetworkClientsCount)
	}

	// reserve this request's slot in the earliest hourly bucket with room --
	// the current hour, or a later one if the current hour's budget is
	// already spent. The bucket has to be known before the request can be
	// admitted (either executed now or scheduled for later), so this always
	// happens before that admission step, not after -- unlike a simple
	// charge, a reservation that turns out to be unusable (concurrency cap
	// or an existing in-progress run, below) has to be explicitly released
	// rather than just not made.
	reservationId, bucketStart, err := ReserveBulkClientRemovalSlot(clientSession.Ctx, clientSession.ByJwt.NetworkId, len(clientIds))
	if err != nil {
		return nil, err
	}

	currentBucket := bulkClientRemovalBucketStart(server.NowUtc())
	if bucketStart.Equal(currentBucket) && len(clientIds) <= RemoveNetworkClientsBatchCount {
		// small enough, and the current hour has room: run synchronously,
		// same as always -- this path predates the reservation system and
		// was never gated by the per-network run_once key or the
		// concurrency cap below either.
		removed := false
		// a batch that fails raises: its slot is released all the same, so
		// the caller's next try reserves it again
		defer func() {
			if !removed {
				server.HandleError(func() {
					CancelBulkClientRemovalReservation(clientSession.Ctx, reservationId)
				})
			}
		}()
		_, err := RemoveNetworkClientsBatch(&RemoveNetworkClientsBatchArgs{
			ClientIds: clientIds,
		}, clientSession)
		if err != nil {
			return nil, err
		}
		removed = true
		return &RemoveNetworkClientsResult{}, nil
	}

	// everything else goes through the background task -- either the
	// request is large enough to need batching regardless of timing, or its
	// reserved slot landed in a future hour and there's no way to make an
	// HTTP caller wait that long synchronously.
	//
	// the deployment-wide concurrency cap is checked here, not before the
	// reservation above -- it only needs to gate work that will actually
	// touch the task system, not a small request that fit the current hour
	// and ran synchronously above. CountAvailableByFunctionName only counts
	// tasks whose run_at has already passed, so requests merely queued for
	// a future hour don't themselves count against this cap; only
	// actually-running (or runnable-now) work does. This count includes
	// this network's own run if one is already in flight -- in that rare
	// case, a network that is itself occupying one of the counted slots
	// gets this generic "too many concurrent runs" signal here instead of
	// the more specific AlreadyInProgress a few lines down. Both are the
	// same instruction to the caller (retry later), so this is a deliberate
	// simplification rather than tracking per-network exclusions. A count
	// that fails or exceeds its statement bound admits nothing: the
	// reservation is released and the error returned.
	concurrentRuns, err := task.CountAvailableByFunctionName(clientSession.Ctx, RemoveNetworkClientsTask)
	if err != nil {
		CancelBulkClientRemovalReservation(clientSession.Ctx, reservationId)
		return nil, err
	}
	if MaxConcurrentBulkClientRemovalRuns <= concurrentRuns {
		CancelBulkClientRemovalReservation(clientSession.Ctx, reservationId)
		return &RemoveNetworkClientsResult{TooManyConcurrentRuns: true}, nil
	}

	// a request queued for a future hour gets its actual run time spread
	// randomly across that hour, rather than firing at exactly the hour's
	// top. CountAvailableByFunctionName above only ever sees currently-
	// runnable work, so it can't tell how large the backlog already queued
	// for a given future hour is; without this jitter, every request a
	// sustained period of heavy bulk-delete traffic pushed into the same
	// future bucket would become eligible at the identical instant,
	// defeating the concurrency cap's purpose the moment that hour arrives.
	// A request landing in the current hour still runs as close to
	// immediately as before -- only deferred requests get spread out.
	runAt := bucketStart
	if currentBucket.Before(bucketStart) {
		runAt = bucketStart.Add(time.Duration(mathrand.Int64N(int64(BulkClientRemovalBucketDuration))))
	}

	// one background bulk-delete run per network at a time.
	// ScheduleTaskInTxIfAbsent (unlike plain ScheduleTask+RunOnce) makes the
	// "only if not already pending" check atomic with the insert -- a single
	// `INSERT ... ON CONFLICT (run_once_key) DO NOTHING`, reporting whether
	// the row was actually inserted. This closes the race a naive
	// check-then-act would have: with check-then-act, two near-simultaneous
	// requests for the same network could both pass the check, and the
	// second's schedule call would then hit ON CONFLICT DO UPDATE -- which
	// merges only timing/priority into the existing row, NOT args_json --
	// silently dropping the second call's client_ids while still reporting
	// success. The atomic insert-or-detect-conflict here means a duplicate
	// is always rejected outright, never silently swallowed.
	scheduled, _ := task.ScheduleTaskIfAbsent(
		RemoveNetworkClientsTask,
		&RemoveNetworkClientsTaskArgs{
			ClientIds: clientIds,
		},
		clientSession,
		runNetworkClientsTaskKey(clientSession.ByJwt.NetworkId),
		// bulk cleanup must never compete with revenue/critical-path tasks
		// (payouts, contract close) under multi-tenant load
		task.Priority(task.TaskPrioritySlowest),
		task.MaxTime(30*time.Minute),
		task.RunAt(runAt),
	)
	if !scheduled {
		// the reservation was made under this network's name, but it turns
		// out there's already a run in progress -- release the slot so it
		// doesn't sit charged against nothing.
		CancelBulkClientRemovalReservation(clientSession.Ctx, reservationId)
		return &RemoveNetworkClientsResult{AlreadyInProgress: true}, nil
	}

	scheduledFor := runAt
	return &RemoveNetworkClientsResult{Scheduled: true, ScheduledFor: &scheduledFor}, nil
}

// number of batches processed per RemoveNetworkClientsTask invocation before
// it self-reschedules the remainder (see RemoveNetworkClientsTaskPost),
// instead of looping over the entire list in one invocation. This bounds
// three things: (1) a single invocation's duration stays well inside
// MaxTime regardless of total list size, (2) if an invocation is retried
// after a crash/timeout, it only re-attempts this bounded chunk, not the
// entire original list, so a run makes durable checkpointed progress instead
// of restarting from the beginning every retry, and (3) a persistently
// failing chunk only blocks its own continuation, not the network's ability
// to ever complete a bulk delete.
const RemoveNetworkClientsTaskBatchLimit = 20

type RemoveNetworkClientsTaskArgs struct {
	ClientIds []server.Id `json:"client_ids"`
}

type RemoveNetworkClientsTaskResult struct {
	// ids not yet processed by this invocation; if non-empty,
	// RemoveNetworkClientsTaskPost reschedules them as a new task under the
	// same run_once key
	RemainingClientIds []server.Id `json:"remaining_client_ids,omitempty"`
}

// RemoveNetworkClientsTask is the background counterpart to
// RemoveNetworkClients for requests larger than RemoveNetworkClientsBatchCount.
// It runs on the taskworker service (not the live request pool) and processes
// up to RemoveNetworkClientsTaskBatchLimit batches of
// RemoveNetworkClientsBatchCount ids, each its own short server.MaintenanceTx
// transaction at TxReadCommitted, mirroring the batching and isolation level
// RemoveDisconnectedNetworkClients already uses for this table. The update is
// idempotent, so a retried or re-run invocation is safe.
func RemoveNetworkClientsTask(
	removeClients *RemoveNetworkClientsTaskArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientsTaskResult, error) {
	if clientSession.ByJwt == nil {
		// unreachable in the normal flow (always scheduled from an
		// authenticated handler with ByJwt set), but this task can outlive
		// the request that scheduled it -- fail loudly rather than panic on
		// a nil dereference if a pending_task row is ever reconstructed
		// with an empty/corrupted client_by_jwt_json
		return nil, fmt.Errorf("Missing network for bulk client removal.")
	}

	clientIds := removeClients.ClientIds
	batches := 0
	for 0 < len(clientIds) && batches < RemoveNetworkClientsTaskBatchLimit {
		batchCount := RemoveNetworkClientsBatchCount
		if len(clientIds) < batchCount {
			batchCount = len(clientIds)
		}
		batch := clientIds[:batchCount]
		clientIds = clientIds[batchCount:]

		server.MaintenanceTx(clientSession.Ctx, func(tx server.PgTx) {
			removeNetworkClientsBatchExec(clientSession.Ctx, tx, batch, clientSession.ByJwt.NetworkId)
		}, server.TxReadCommitted)
		batches += 1
	}

	return &RemoveNetworkClientsTaskResult{
		RemainingClientIds: clientIds,
	}, nil
}

// RemoveNetworkClientsTaskPost reschedules any remainder left by
// RemoveNetworkClientsTask under the SAME run_once key as the original
// request, so the "one run per network" guarantee holds for the full
// duration of a multi-invocation run and not just its first invocation --
// otherwise the key would free up as soon as the first chunk finished, even
// though most of the list might still be unprocessed, and a second
// concurrent request would incorrectly be allowed through.
//
// This reschedules with plain ScheduleTaskInTx (ON CONFLICT DO UPDATE), not
// ScheduleTaskInTxIfAbsent (ON CONFLICT DO NOTHING): the finishing task's own
// pending_task row is deleted as part of this same evaluation transaction,
// so the run_once key is guaranteed free at the point this INSERT runs --
// there's no possible conflict with a legitimate concurrent request here,
// only with the row this exact chain just vacated.
func RemoveNetworkClientsTaskPost(
	removeClients *RemoveNetworkClientsTaskArgs,
	result *RemoveNetworkClientsTaskResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if clientSession.ByJwt == nil {
		// unreachable in the normal flow, but same rationale as the guard in
		// RemoveNetworkClientsTask: if a corrupted/empty client_by_jwt_json
		// row reaches the post phase, fail loudly rather than nil-deref.
		return fmt.Errorf("Missing network for bulk client removal post.")
	}
	if 0 < len(result.RemainingClientIds) {
		task.ScheduleTaskInTx(
			tx,
			RemoveNetworkClientsTask,
			&RemoveNetworkClientsTaskArgs{
				ClientIds: result.RemainingClientIds,
			},
			clientSession,
			runNetworkClientsTaskKey(clientSession.ByJwt.NetworkId),
			task.Priority(task.TaskPrioritySlowest),
			task.MaxTime(30*time.Minute),
		)
	}
	return nil
}

type NetworkClientsResult struct {
	Clients []*NetworkClientInfo `json:"clients"`

	// in a page of the devices list (ListNetworkClients): the cursor of the
	// next page, absent on the last page, in a one-device answer and in the
	// whole list
	NextCursor *string `json:"next_cursor,omitempty"`

	// on the first page of the devices list by order alone
	// (network_client_list_recent.go)
	Counts *NetworkClientCounts `json:"counts,omitempty"`
	// beside the counts: the network has more devices that signed in lately than
	// its devices are shown to each other live (NetworkPeersEnabled), so an app's
	// list of them is empty
	PeersOff bool `json:"peers_off,omitempty"`

	// in the first page of the devices list of an app whose network has more
	// clients than an app can read (network_client_list_newest.go): the clients
	// are its newest devices, its providers are left out, and no page follows.
	// Absent otherwise
	NewestDevicesOnly bool `json:"newest_devices_only,omitempty"`

	// what the network's plan does with the Pro-only proxy features, in the
	// proxies list only (GetNetworkProxies)
	Plan *NetworkProxiesPlan `json:"plan,omitempty"`

	// the network's live warning for a hosted proxy that sent to SMTP's port
	// 25, in the proxies list only (GetNetworkProxies,
	// network_ban_warning_model.go): the apps and ur.io show it where they
	// list the proxies. Absent when the network has none
	SmtpWarning *NetworkSmtpWarning `json:"smtp_warning,omitempty"`
}

// NetworkProxiesPlan is the plan beside the network's proxies, so an app can
// say what a proxy's Pro-only features (NetworkClientInfo.ProFeatures) will do
// on this plan: the apps' "Pro features in use" notice.
type NetworkProxiesPlan struct {
	// the network holds Pro now, read live (IsProNetwork), never from the
	// jwt's pro claim, which is stale after an upgrade or a lapse
	Pro bool `json:"pro"`
	// pro.yml enforce_features: a network without Pro is refused the Pro-only
	// features, at issuance (auth-client issues no SOCKS url and no WireGuard
	// config) and at the proxy, for the credentials it already holds (a SOCKS
	// sign-in is refused, a WireGuard peer is dropped). While false, every
	// plan uses them.
	ProFeaturesEnforced bool `json:"pro_features_enforced"`
	// what the plan does with hosted proxies themselves: HostedProxiesIncluded,
	// HostedProxiesGrace or HostedProxiesProRequired (hosted_proxy_plan.go).
	// Absent until they become a part of Pro. The proxies are listed in every
	// state: none is removed for the plan.
	HostedProxies string `json:"hosted_proxies,omitempty"`
	// when a grace ends, in UTC, only with HostedProxiesGrace
	HostedProxiesEndTime *time.Time `json:"hosted_proxies_end_time,omitempty"`
}

// NetworkClientInfo is one row of the network's device list. The client's
// resident (`NetworkClientResident`: the exchange host, service, block and
// internal ports the platform runs it on) is internal routing state and is
// not part of the api view.
type NetworkClientInfo struct {
	NetworkClient

	// Desktop menu display only. Never includes child client ids or pairings.
	SidecarIds []server.Id `json:"sidecar_ids,omitempty"`

	// §7.7's mark of an sdk's device client whose forwarding role left legacy
	// (owner decision 106); false for a legacy client and in a binary that does
	// not link MG0
	AclEnforcing bool `json:"acl_enforcing"`

	Connections []*NetworkClientConnection `json:"connections,omitempty"`

	// the unique exit of a hosted proxy created with unique_exit, in the
	// proxies list only
	Exit *ProxyExit `json:"exit,omitempty"`

	// the Pro-only features (FeatureSocksProxy, FeatureWireguardProxy) the
	// hosted proxy used within ProxyFeatureUseWindow, in the proxies list
	// only: what the proxy stops serving to a network without Pro once
	// enforce_features is on, for a proxy that actually uses it
	// (proxyClientProFeatures)
	ProFeatures []string `json:"pro_features,omitempty"`

	// the concurrent client limit's hold on the hosted proxy, in the proxies
	// list only (addProxyClientLimitToClientList): the network's connected
	// top-level clients fill its limit and the proxy is not one of them, so
	// its connection is refused when it goes active now and its traffic waits
	// until a slot frees. The refusal is the one client creation gives at the
	// limit: upgrade_required when UR Pro lifts it. Absent otherwise, and
	// always while enforce_concurrent_clients is off.
	ClientLimit *AuthNetworkClientError `json:"client_limit,omitempty"`
}

type NetworkClientConnection struct {
	ClientId          server.Id  `json:"client_id"`
	ConnectionId      server.Id  `json:"connection_id"`
	ConnectTime       time.Time  `json:"connect_time"`
	DisconnectTime    *time.Time `json:"disconnect_time,omitempty"`
	ConnectionHost    string     `json:"connection_host"`
	ConnectionService string     `json:"connection_service"`
	ConnectionBlock   string     `json:"connection_block"`
}

// Builds the wire result, in the order given, with an allocated empty slice.
// JSON null is not the collection contract and older SDK views dereferenced
// the generated list.
func newNetworkClientsResult(clientInfos []*NetworkClientInfo) *NetworkClientsResult {
	clients := make([]*NetworkClientInfo, 0, len(clientInfos))
	clients = append(clients, clientInfos...)
	return &NetworkClientsResult{Clients: clients}
}

// networkClientListKind selects which of a network's clients a list returns.
type networkClientListKind int

const (
	// the network's devices: top-level clients (no `source_client_id`) that
	// are not hosted proxy devices
	networkClientListDevices networkClientListKind = 0
	// the network's hosted proxy devices: clients with a `proxy_device_config`
	// row (the "resident proxy" DeviceLocals the proxy host runs), each with
	// its `proxy_client` credentials
	networkClientListProxies networkClientListKind = 1
)

// GetNetworkClients lists the network's devices: every top-level client (no
// `source_client_id`) that is not a hosted proxy device, with no provide-mode
// qualification. Child clients never appear, and neither do the "resident
// proxy" devices the proxy host runs for the network's proxies; those are
// listed by GetNetworkProxies. This is what the apps' device lists show.
func GetNetworkClients(clientSession *session.ClientSession) (*NetworkClientsResult, error) {
	return getNetworkClientList(clientSession, networkClientListDevices, nil)
}

// A devices list request's query (GET /network/clients with one of these). Empty
// is absent.
type ListNetworkClientsArgs struct {
	// one device of the network: the answer lists it alone, or none when the
	// network has no such device. Not with `Cursor` or `Limit`.
	ClientId string
	// the `next_cursor` of the previous page; empty for the first page
	Cursor string
	// the page size; empty for the default
	Limit string
	// NetworkClientsOrderRecent for the order that people read the list in
	// (network_client_list_recent.go); empty for the client ids'
	Order string
	// with Order alone: a text to look for, and the devices that are shown, a
	// NetworkClientsShow* value
	Search string
	Show   string
}

// The rows a list reads: one client, or a page in client id order, the order
// of the indexes network_client_network_id_client_id (network_id, client_id)
// and network_client_network_id_active_client_id (network_id, active,
// client_id). Nil reads the whole list.
type networkClientListFilter struct {
	clientId *server.Id

	// the listed clients by id, in client id order: the proxies list's ids
	// from its previous read at an unchanged revision (getNetworkProxyList),
	// or a large network's newest devices (newestNetworkDeviceClientIds). Each
	// still passes every test of the list. Empty lists none.
	clientIds []server.Id

	afterClientId *server.Id
	limit         int
}

// The devices list of GetNetworkClients one device or a page at a time, so an
// answer is bounded however many devices the network has. A page's
// `next_cursor` is absent on the last page. An app's first page of a network
// with more clients than the app can read holds the newest devices alone
// (network_client_list_newest.go); one that asks for an `order` reads every
// device (network_client_list_recent.go). An invalid value, a `client_id` with
// any other, and a `search` or `show` without an `order` are a 400.
func ListNetworkClients(listNetworkClients *ListNetworkClientsArgs, clientSession *session.ClientSession) (*NetworkClientsResult, error) {
	switch {
	case listNetworkClients.Order == NetworkClientsOrderRecent && listNetworkClients.ClientId == "":
		return listRecentNetworkClients(listNetworkClients, clientSession, DefaultNetworkClientListRecentSettings())
	case listNetworkClients.Order != "" && listNetworkClients.Order != NetworkClientsOrderRecent:
		return nil, fmt.Errorf("%d order must be recent.", http.StatusBadRequest)
	case listNetworkClients.ClientId != "" && listNetworkClients.Order+listNetworkClients.Search+listNetworkClients.Show != "":
		return nil, fmt.Errorf("%d client_id can't be combined with order, search or show.", http.StatusBadRequest)
	case listNetworkClients.Search+listNetworkClients.Show != "":
		return nil, fmt.Errorf("%d search and show need order.", http.StatusBadRequest)
	}
	filter := &networkClientListFilter{}
	if listNetworkClients.ClientId != "" {
		if listNetworkClients.Cursor != "" || listNetworkClients.Limit != "" {
			return nil, fmt.Errorf("%d client_id can't be combined with limit or cursor.", http.StatusBadRequest)
		}
		clientId, err := server.ParseId(listNetworkClients.ClientId)
		if err != nil {
			return nil, fmt.Errorf("%d Invalid client_id.", http.StatusBadRequest)
		}
		filter.clientId = &clientId
	} else {
		limit, err := ParseListPageLimit(listNetworkClients.Limit, MaxNetworkClientsPageLimit)
		if err != nil {
			return nil, err
		}
		afterClientId, err := decodeIdListPageCursor(listNetworkClients.Cursor)
		if err != nil {
			return nil, err
		}
		filter.afterClientId = afterClientId
		filter.limit = limit
		if afterClientId == nil && appReadsNetworkClientList(clientSession) {
			if newestClientIds, newestOnly := newestNetworkDeviceClientIds(clientSession.Ctx, clientSession.ByJwt.NetworkId, limit); newestOnly {
				result, err := getNetworkClientList(clientSession, networkClientListDevices, &networkClientListFilter{
					clientIds: newestClientIds,
				})
				if result != nil {
					result.NewestDevicesOnly = true
				}
				return result, err
			}
		}
	}
	return getNetworkClientList(clientSession, networkClientListDevices, filter)
}

// GetNetworkProxies lists the network's hosted proxy devices (clients with a
// `proxy_device_config` row) with their `proxy_client` credentials. Everything
// else about a row (resident, connections, roles, provide mode) reads the same
// as GetNetworkClients. Each proxy also says which Pro-only features it used
// recently, and the list carries the network's plan
// (addProxyProFeaturesToClientList). A proxy the concurrent client limit holds
// off says so (addProxyClientLimitToClientList).
func GetNetworkProxies(clientSession *session.ClientSession) (*NetworkClientsResult, error) {
	result, err := getNetworkProxyList(clientSession)
	if err != nil || result == nil {
		return result, err
	}
	addProxyWgPeersToClientList(clientSession.Ctx, result)
	addProxyOpenVpnProfilesToClientList(clientSession.Ctx, result)
	addProxyExitsToClientList(clientSession.Ctx, result)
	addProxyProFeaturesToClientList(clientSession.Ctx, clientSession.ByJwt.NetworkId, result)
	addSmtpWarningToClientList(clientSession.Ctx, clientSession.ByJwt.NetworkId, result)
	addProxyClientLimitToClientList(clientSession.Ctx, clientSession.ByJwt.NetworkId, result)
	return result, nil
}

// addSmtpWarningToClientList reports the network's live SMTP warning beside
// its proxies (network_ban_warning_model.go). Read best effort: a list that
// cannot reach it still lists the proxies, with no warning.
func addSmtpWarningToClientList(ctx context.Context, networkId server.Id, result *NetworkClientsResult) {
	err := server.HandleError(func() {
		result.SmtpWarning = GetNetworkSmtpWarning(ctx, networkId, server.NowUtc(), DefaultNetworkBanWarningSettings())
	})
	if err != nil {
		glog.Infof("[nc][%s]smtp warning unread, listed without it: %v\n", networkId, err)
		result.SmtpWarning = nil
	}
}

// addProxyProFeaturesToClientList marks each proxy with the Pro-only features
// it used within ProxyFeatureUseWindow, as the proxies recorded them
// (proxy_feature_use_model.go), and reports the network's plan beside them.
// The plan's Pro is read live and does not depend on the rollout switch, so an
// app can warn a network without Pro before enforce_features turns on
// (pro.yml): the apps' "Pro features in use" notice, which shows for a network
// without Pro whose proxies list any. The marks are read best effort: a list
// that cannot reach them still lists the proxies, with no Pro features.
func addProxyProFeaturesToClientList(ctx context.Context, networkId server.Id, result *NetworkClientsResult) {
	c := Pro()
	now := server.NowUtc()
	var uses map[server.Id]map[string]time.Time
	// with no Pro-only proxy feature (no pro.yml) no proxy lists one, and the
	// marks are not read
	if c.ProOnlyFeature(FeatureSocksProxy) || c.ProOnlyFeature(FeatureWireguardProxy) || c.ProOnlyFeature(FeatureOpenVpnProxy) {
		proxyIds := []server.Id{}
		for _, client := range result.Clients {
			if client.ProxyClient != nil {
				proxyIds = append(proxyIds, client.ProxyClient.ProxyId)
			}
		}
		var err error
		uses, err = GetProxyFeatureUses(ctx, proxyIds)
		if err != nil {
			glog.Infof("[nc][%s]proxy feature uses unread, listed without Pro features: %s\n", networkId, err)
			uses = nil
		}
	}
	hostedProxies := NetworkHostedProxies(ctx, networkId, now)
	result.Plan = &NetworkProxiesPlan{
		Pro:                 IsProNetwork(ctx, networkId),
		ProFeaturesEnforced: c.EnforceFeatures,
		HostedProxies:       hostedProxies.State,
	}
	if !hostedProxies.EndTime.IsZero() {
		result.Plan.HostedProxiesEndTime = &hostedProxies.EndTime
	}
	// included without Pro is an Embed allowance: a proxy loses none of the
	// features it has, so they are not listed as Pro's
	embed := hostedProxies.State == HostedProxiesIncluded && !result.Plan.Pro
	for _, client := range result.Clients {
		var proxyUses map[string]time.Time
		if client.ProxyClient != nil {
			proxyUses = uses[client.ProxyClient.ProxyId]
		}
		client.ProFeatures = proxyClientProFeatures(c, client.ProxyClient, proxyUses, now)
		if embed {
			client.ProFeatures = slices.DeleteFunc(client.ProFeatures, func(feature string) bool {
				return embedIncludesProxyFeature(c, feature, now)
			})
		}
	}
}

// proxyClientProFeatures lists the Pro-only features a proxy used within
// ProxyFeatureUseWindow before now: FeatureSocksProxy for a SOCKS sign-in with
// its credentials, FeatureWireguardProxy for a completed WireGuard handshake,
// as the proxy recorded them (uses, from ProxyFeatureUses). These are what the
// proxy gates per network once enforce_features is on (proxy/server.go
// validUser, validWgClients), for a proxy that actually uses them. Holding the
// credentials is not use: every proxy issued while enforcement was dark holds
// a SOCKS url, and one that serves only HTTP or HTTPS loses nothing. A feature
// the free plan also includes is no Pro feature, and neither is one no plan
// includes (no pro.yml). Nil for a proxy that used neither.
func proxyClientProFeatures(c *ProConfig, proxyClient *ProxyClient, uses map[string]time.Time, now time.Time) []string {
	if proxyClient == nil {
		return nil
	}
	since := now.Add(-ProxyFeatureUseWindow)
	var features []string
	for _, feature := range proxyFeatureUseFeatures {
		if c.ProOnlyFeature(feature) && proxyFeatureUsedSince(uses, feature, since) {
			features = append(features, feature)
		}
	}
	return features
}

// addProxyExitsToClientList reports each unique-exit proxy's exit in the list.
func addProxyExitsToClientList(ctx context.Context, result *NetworkClientsResult) {
	clientIds := make([]server.Id, 0, len(result.Clients))
	for _, client := range result.Clients {
		clientIds = append(clientIds, client.ClientId)
	}
	if len(clientIds) == 0 {
		return
	}
	exits := GetProxyExits(ctx, clientIds)
	for _, client := range result.Clients {
		if exit, ok := exits[client.ClientId]; ok {
			client.Exit = exit
		}
	}
}

// The settings the client lists read under (getNetworkClientList). A large
// network's estimates price a one-worker Gather as cheapest for the listing
// (its generic plan on Main is one, 2026-12-13), so the proxies listing could
// launch a parallel worker on each of its 34 to 48 calls a second, a large
// share of Main's 50 launches a second, with "could not map dynamic shared
// memory segment" errors when a list ended before its worker attached. The
// lists read with parallel workers off, and each call is planned for its own
// network, so no session's cached generic plan brings a Gather back.
var networkClientListSessionSettings = []string{
	`SET LOCAL max_parallel_workers_per_gather = 0`,
	`SET LOCAL plan_cache_mode = force_custom_plan`,
}

// Testing_NetworkClientListSession, when set, runs before the client list's
// reads (getNetworkClientList) on the session that makes them, so a test can
// read the settings they run under. Test only, and never set in production.
var Testing_NetworkClientListSession func(ctx context.Context, query server.PgCanQuery)

// Testing_NetworkClientListBaseRead, when set, runs on the client list's
// session right after its first read, the listed clients (getNetworkClientList),
// so a test can read what that read cost. Test only, and never set in
// production.
var Testing_NetworkClientListBaseRead func(ctx context.Context, query server.PgCanQuery)

// Testing_NetworkClientListRowRead, when set, runs for each row the client
// list's role and connection reads return (getNetworkClientList), before the
// row is matched to a listed client, with the read ("roles" or "connections")
// and the row's client. It exists so a test can see whose rows a list reads.
// Test only, and never set in production.
var Testing_NetworkClientListRowRead func(read string, clientId server.Id)

// A nil filter reads the whole list (networkClientListFilter).
func getNetworkClientList(clientSession *session.ClientSession, kind networkClientListKind, filter *networkClientListFilter) (*NetworkClientsResult, error) {
	var clientsResult *NetworkClientsResult
	var clientsErr error

	// a hosted proxy device is a client with a `proxy_device_config` row, the
	// same test the peer registry uses to keep proxies out of the peer list
	kindFilter := `
					network_client.source_client_id IS NULL AND
					NOT EXISTS (
						SELECT 1 FROM proxy_device_config
						WHERE proxy_device_config.client_id = network_client.client_id
					)`
	if kind == networkClientListProxies {
		kindFilter = `
					EXISTS (
						SELECT 1 FROM proxy_device_config
						WHERE proxy_device_config.client_id = network_client.client_id
					)`
	}

	// §7.7's acl_enforcing, from the owner row MG0 links
	aclEnforcingColumn := `false`
	aclEnforcingJoin := ``
	if server.SidecarMg0Linked() {
		aclEnforcingColumn = `COALESCE(network_client_owner.acl_enforcing, false)`
		aclEnforcingJoin = `
				LEFT JOIN network_client_owner ON
					network_client_owner.client_id = network_client.client_id`
	}

	listArgs := []any{clientSession.ByJwt.NetworkId, ProvideModePublic}
	listFilter := ""
	if filter != nil {
		if filter.clientIds != nil {
			listFilter = ` AND
					network_client.client_id = ANY($3::uuid[])
				ORDER BY network_client.client_id`
			listArgs = append(listArgs, filter.clientIds)
		} else if filter.clientId != nil {
			listFilter = ` AND
					network_client.client_id = $3`
			listArgs = append(listArgs, *filter.clientId)
		} else {
			// one row past the page says there is a next page
			listFilter = `
				ORDER BY network_client.client_id
				LIMIT $3`
			listArgs = append(listArgs, filter.limit+1)
			if filter.afterClientId != nil {
				listFilter = ` AND
					$4 < network_client.client_id` + listFilter
				listArgs = append(listArgs, *filter.afterClientId)
			}
		}
	}

	// One read-only transaction, so the reads share a snapshot and the
	// session settings below hold for them alone.
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		for _, setting := range networkClientListSessionSettings {
			server.RaisePgResult(tx.Exec(clientSession.Ctx, setting))
		}
		if Testing_NetworkClientListSession != nil {
			Testing_NetworkClientListSession(clientSession.Ctx, tx)
		}
		result, err := tx.Query(
			clientSession.Ctx,
			`
				SELECT
					network_client.client_id,
					network_client.source_client_id,
					network_client.description,
					network_client.device_id,
					network_client.network_id,
					device.device_name,
					device.device_spec,
					network_client.create_time,
					network_client.auth_time,
					network_client.principal,
					provide_key.provide_mode,
					proxy_client.proxy_client_json,
					`+aclEnforcingColumn+`
				FROM network_client
				LEFT JOIN provide_key ON
					provide_key.client_id = network_client.client_id AND
					provide_key.provide_mode = $2
				LEFT JOIN device ON
					device.device_id = network_client.device_id
				LEFT JOIN proxy_client ON
					proxy_client.client_id = network_client.client_id`+aclEnforcingJoin+`
				WHERE
					network_client.network_id = $1 AND
					network_client.active = true AND`+kindFilter+listFilter+`
			`,
			listArgs...,
		)
		// in the order read: a page's is client id order
		listedClientInfos := []*NetworkClientInfo{}
		server.WithPgResult(result, err, func() {

			for result.Next() {
				clientInfo := &NetworkClientInfo{}
				var deviceName_ *string
				var deviceSpec_ *string
				var proxyClientJson *string
				server.Raise(result.Scan(
					&clientInfo.ClientId,
					&clientInfo.SourceClientId,
					&clientInfo.Description,
					&clientInfo.DeviceId,
					&clientInfo.NetworkId,
					&deviceName_,
					&deviceSpec_,
					&clientInfo.CreateTime,
					&clientInfo.AuthTime,
					&clientInfo.Principal,
					&clientInfo.ProvideMode,
					&proxyClientJson,
					&clientInfo.AclEnforcing,
				))
				if deviceName_ != nil {
					clientInfo.DeviceName = *deviceName_
				}
				if deviceSpec_ != nil {
					clientInfo.DeviceSpec = *deviceSpec_
				}
				// the credentials belong to the proxies list only
				if kind == networkClientListProxies && proxyClientJson != nil {
					var proxyClient ProxyClient
					err := json.Unmarshal([]byte(*proxyClientJson), &proxyClient)
					if err == nil {
						clientInfo.ProxyClient = &proxyClient
					}
				}
				listedClientInfos = append(listedClientInfos, clientInfo)
			}
		})
		if Testing_NetworkClientListBaseRead != nil {
			Testing_NetworkClientListBaseRead(clientSession.Ctx, tx)
		}

		var nextCursor *string
		if filter != nil && filter.clientIds == nil && filter.clientId == nil && filter.limit < len(listedClientInfos) {
			listedClientInfos = listedClientInfos[:filter.limit]
			encodedCursor := encodeIdListPageCursor(listedClientInfos[filter.limit-1].ClientId)
			nextCursor = &encodedCursor
		}
		clientInfos := map[server.Id]*NetworkClientInfo{}
		for _, clientInfo := range listedClientInfos {
			clientInfos[clientInfo.ClientId] = clientInfo
		}

		// The roles and live connections of the listed clients alone, read by
		// their ids. A network's active clients include every window its
		// devices and hosted proxies mint, so reading the network's active
		// clients here read thousands of rows that a list then dropped (a
		// hosted proxy network's proxies list, Main 2026-12-13). A client the
		// first read listed keeps its rows even if it was deactivated since,
		// as the list already shows it. A list with no client reads neither.
		listedClientIds := make([]server.Id, 0, len(listedClientInfos))
		for _, clientInfo := range listedClientInfos {
			listedClientIds = append(listedClientIds, clientInfo.ClientId)
		}
		if len(listedClientIds) == 0 {
			clientsResult = newNetworkClientsResult(listedClientInfos)
			return
		}

		if kind == networkClientListDevices && server.SidecarMg1Linked() {
			readDeviceSidecarsInTx(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, listedClientIds, clientInfos)
		}

		result, err = tx.Query(
			clientSession.Ctx,
			`
				SELECT
					network_client_role.client_id,
					network_client_role.role
				FROM network_client_role
				WHERE
					network_client_role.client_id = ANY($1::uuid[])
				ORDER BY network_client_role.role
			`,
			listedClientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var role string
				server.Raise(result.Scan(&clientId, &role))
				if Testing_NetworkClientListRowRead != nil {
					Testing_NetworkClientListRowRead("roles", clientId)
				}
				if clientInfo, ok := clientInfos[clientId]; ok {
					clientInfo.Roles = append(clientInfo.Roles, role)
				}
			}
		})

		result, err = tx.Query(
			clientSession.Ctx,
			`
				SELECT
					network_client_connection.client_id,
					network_client_connection.connection_id,
					network_client_connection.connect_time,
					network_client_connection.disconnect_time,
					network_client_connection.connection_host,
					network_client_connection.connection_service,
					network_client_connection.connection_block
				FROM network_client_connection
				WHERE
					network_client_connection.client_id = ANY($1::uuid[]) AND
					network_client_connection.connected
			`,
			listedClientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				clientConnection := &NetworkClientConnection{}
				server.Raise(result.Scan(
					&clientConnection.ClientId,
					&clientConnection.ConnectionId,
					&clientConnection.ConnectTime,
					&clientConnection.DisconnectTime,
					&clientConnection.ConnectionHost,
					&clientConnection.ConnectionService,
					&clientConnection.ConnectionBlock,
				))
				if Testing_NetworkClientListRowRead != nil {
					Testing_NetworkClientListRowRead("connections", clientConnection.ClientId)
				}
				if clientInfo, ok := clientInfos[clientConnection.ClientId]; ok {
					clientInfo.Connections = append(clientInfo.Connections, clientConnection)
				}
				// else read appears to be inconsistent
			}
		})

		clientsResult = newNetworkClientsResult(listedClientInfos)
		clientsResult.NextCursor = nextCursor
	}, pgx.ReadOnly)

	if clientsResult != nil && 0 < len(clientsResult.Clients) {
		server.Redis(clientSession.Ctx, func(r server.RedisClient) {
			// the pending connection keys use per-client hash tags (different
			// slots), so use per-key gets in a plain pipeline, which
			// auto-routes per slot on cluster (mget would be cross-slot)
			getCmds := make([]*redis.StringCmd, len(clientsResult.Clients))
			r.Pipelined(clientSession.Ctx, func(pipe redis.Pipeliner) error {
				for i, clientInfo := range clientsResult.Clients {
					getCmds[i] = pipe.Get(clientSession.Ctx, pendingClientConnectionKey(clientInfo.ClientId))
				}
				return nil
			})
			for i, clientInfo := range clientsResult.Clients {
				clientId := clientInfo.ClientId
				unixMilliStr, err := getCmds[i].Result()
				if err != nil {
					// a missing key means no pending connection
					if !errors.Is(err, redis.Nil) {
						clientsErr = err
					}
					continue
				}
				unixMilli, err := strconv.ParseInt(unixMilliStr, 10, 64)
				if err == nil {
					connectTime := time.UnixMilli(unixMilli)
					pendingClientConnection := &NetworkClientConnection{
						ClientId:     clientId,
						ConnectionId: clientId,
						ConnectTime:  connectTime,
					}
					clientInfo.Connections = append(clientInfo.Connections, pendingClientConnection)
				}
			}
		})
	}

	return clientsResult, clientsErr
}

// the hash tag is per client so the keys spread across cluster slots. A
// previous format, `{pending_client_connection}_<clientId>`, put every key
// under one shared tag (a single slot/node hot spot); the keys carry a short
// ttl, so old-format keys expired on their own.
func pendingClientConnectionKey(clientId server.Id) string {
	return fmt.Sprintf("{pcc_%s}", clientId)
}

func SetPendingNetworkClientConnection(ctx context.Context, clientId server.Id, expire time.Duration) {
	server.Redis(ctx, func(r server.RedisClient) {
		unixMilliStr := strconv.FormatInt(server.NowUtc().UnixMilli(), 10)
		r.Set(
			ctx,
			pendingClientConnectionKey(clientId),
			unixMilliStr,
			expire,
		)
	})
}

type NetworkClient struct {
	ClientId       server.Id  `json:"client_id"`
	SourceClientId *server.Id `json:"source_client_id,omitempty"`
	DeviceId       server.Id  `json:"device_id"`
	NetworkId      server.Id  `json:"network_id"`
	Description    string     `json:"description"`
	DeviceName     string     `json:"device_name"`
	DeviceSpec     string     `json:"device_spec"`

	CreateTime time.Time `json:"create_time"`
	AuthTime   time.Time `json:"auth_time"`

	// identity roles and principal assigned at creation
	Roles     []string `json:"roles,omitempty"`
	Principal string   `json:"principal,omitempty"`

	ProvideMode *ProvideMode `json:"provide_mode,omitempty"`
	ProxyClient *ProxyClient `json:"proxy_client,omitempty"`
}

func GetNetworkClient(ctx context.Context, clientId server.Id) *NetworkClient {
	var networkClient *NetworkClient

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_client.network_id,
					network_client.description,
					device.device_name,
					device.device_spec,
					network_client.create_time,
					network_client.auth_time,
					network_client.principal,
					provide_key.provide_mode,
					proxy_client.proxy_client_json
				FROM network_client
				LEFT JOIN provide_key ON
					provide_key.client_id = network_client.client_id AND
					provide_key.provide_mode = $2
				LEFT JOIN device ON
					device.device_id = network_client.device_id
				LEFT JOIN proxy_client ON
					proxy_client.client_id = network_client.client_id
				WHERE
					network_client.client_id = $1 AND
					network_client.active = true
			`,
			clientId,
			ProvideModePublic,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				networkClient = &NetworkClient{
					ClientId: clientId,
				}
				var deviceName_ *string
				var deviceSpec_ *string
				var proxyClientJson *string
				server.Raise(result.Scan(
					&networkClient.NetworkId,
					&networkClient.Description,
					&deviceName_,
					&deviceSpec_,
					&networkClient.CreateTime,
					&networkClient.AuthTime,
					&networkClient.Principal,
					&networkClient.ProvideMode,
					&proxyClientJson,
				))
				if deviceName_ != nil {
					networkClient.DeviceName = *deviceName_
				}
				if deviceSpec_ != nil {
					networkClient.DeviceSpec = *deviceSpec_
				}
				if proxyClientJson != nil {
					var proxyClient ProxyClient
					err := json.Unmarshal([]byte(*proxyClientJson), &proxyClient)
					if err == nil {
						networkClient.ProxyClient = &proxyClient
					}
				}
			}
		})

		if networkClient == nil {
			return
		}

		result, err = conn.Query(
			ctx,
			`
				SELECT role FROM network_client_role
				WHERE client_id = $1
				ORDER BY role
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var role string
				server.Raise(result.Scan(&role))
				networkClient.Roles = append(networkClient.Roles, role)
			}
		})
	})

	return networkClient
}

func GetNetworkClientNetwork(ctx context.Context, clientId server.Id) (networkId *server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_id
			FROM network_client
			WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var networkId_ server.Id
				server.Raise(result.Scan(&networkId_))
				networkId = &networkId_
			}
		})
	})
	return
}

// NetworkClientLifecycle is the bounded lifecycle class used when diagnosing
// contract routing. It deliberately excludes client and network identifiers so
// callers can expose it as a metric label without creating unbounded series or
// leaking customer identity.
type NetworkClientLifecycle string

const (
	NetworkClientLifecycleMissing         NetworkClientLifecycle = "missing"
	NetworkClientLifecycleActiveTop       NetworkClientLifecycle = "active_top"
	NetworkClientLifecycleInactiveTop     NetworkClientLifecycle = "inactive_top"
	NetworkClientLifecycleActiveDerived   NetworkClientLifecycle = "active_derived"
	NetworkClientLifecycleInactiveDerived NetworkClientLifecycle = "inactive_derived"
)

// NetworkClientSourceOwner is a server-derived, bounded owner class for a
// contract endpoint. It distinguishes the durable egress-prober network from
// every other known network and keeps incomplete identity state explicit. The
// value is safe for a metric label because it is never accepted from a client
// and cannot carry a client, network, device, or application identifier.
type NetworkClientSourceOwner string

const (
	NetworkClientSourceOwnerUnknown      NetworkClientSourceOwner = "unknown"
	NetworkClientSourceOwnerEgressProber NetworkClientSourceOwner = "egress_prober"
	NetworkClientSourceOwnerOther        NetworkClientSourceOwner = "other"
)

type ProvideRelationshipDetails struct {
	Mode                 ProvideMode
	SourceLifecycle      NetworkClientLifecycle
	DestinationLifecycle NetworkClientLifecycle
	SourceOwner          NetworkClientSourceOwner
	DestinationOwner     NetworkClientSourceOwner
	// Each end's network, read on every leg in the same query, nil for a client
	// the server does not have: what C13 seals as source_network_id (D-PROTO-19),
	// and how §6.10.1's Service rule finds an urnetwork-edge end.
	SourceNetworkId      *server.Id
	DestinationNetworkId *server.Id
	// Each end's sidecar mark, and whether the source declares no egress
	// (network_client_owner, §7.4 and DESIGN.md 20.8), read where MG0 is linked
	// and false elsewhere. CreateContract refuses a declared source a Public
	// contract in any network, from these, since it holds a client id and no
	// token there.
	SourceStrictExp        bool
	DestinationStrictExp   bool
	SourceDeclaresNoEgress bool
	// Each end's facts for §8.10's contract gate (ACL-M4-01) and C13's seals,
	// read in the same query by GetProvideRelationshipDetailsWithAcl where MG0,
	// MG1 and MG2 are linked; nil otherwise, and for a client the server does
	// not have.
	SourceAcl      *ProvideRelationshipAclEnd
	DestinationAcl *ProvideRelationshipAclEnd
}

// One end of a contract as §8.10's gate reads it (D-ACL-3, D-ACL-5, I-10;
// plan-ACL-nonsidecar-subjects): the client's network and the subject it acts
// as, all from the relationship's one query, so the gate adds no query
// (R-ACL-8).
type ProvideRelationshipAclEnd struct {
	// The client's network.
	NetworkId server.Id
	// The client this one acts as (D-ACL-3): its stored acl_subject_client_id,
	// else itself when it is top-level or a sidecar's own client, which its
	// binding names, as GetNetworkClientAclSubject resolves it; nil when
	// neither tells it, or when the subject is no client of this network.
	SubjectClientId *server.Id
	// The sidecar its subject is bound to (sidecar_identity_binding), nil for
	// none.
	SidecarId *server.Id
	// The subject's owner row (network_client_owner, §7.7): its member, nil for
	// a tagged or legacy client, and its marks, false with no row.
	MemberId     *server.Id
	Tagged       bool
	Ephemeral    bool
	StrictExp    bool
	AclEnforcing bool
	// Whether a hosted proxy device's config (proxy_device_config) names the
	// client, its source client or its subject: §18's hosted device (I-10).
	Hosted bool
	// The subject's identity roles and principal (Embed networks).
	Roles     []string
	Principal string
}

// Whether a contract in provideMode is refused because its source is a sidecar
// that declares no egress (DESIGN.md 20.8): no Public contract, in any network,
// with or without an ACL head row (plan-QUOTA-small-readings #14). CreateContract
// asks it, and ACL-M4-01's contract gate calls the same check.
func (self ProvideRelationshipDetails) DeclaredSourceRefused(provideMode ProvideMode) bool {
	return provideMode == ProvideModePublic && self.SourceDeclaresNoEgress
}

func networkClientLifecycle(active *bool, sourceClientId *server.Id) NetworkClientLifecycle {
	if active == nil {
		return NetworkClientLifecycleMissing
	}
	if sourceClientId != nil {
		if *active {
			return NetworkClientLifecycleActiveDerived
		}
		return NetworkClientLifecycleInactiveDerived
	}
	if *active {
		return NetworkClientLifecycleActiveTop
	}
	return NetworkClientLifecycleInactiveTop
}

// GetProvideRelationshipDetails resolves the same relationship as
// GetProvideRelationship while carrying bounded endpoint lifecycle and both
// owner classes from that exact database snapshot. CreateContract already
// needs this lookup; returning the extra columns makes failure telemetry causal
// without an additional query on the hot path. Ownership compares the source's
// network with the durable prober ownership, so client credential rotation and
// arbitrarily nested derived clients retain the same bounded owner without
// exposing either identity.
func GetProvideRelationshipDetails(ctx context.Context, clientIdA server.Id, clientIdB server.Id) ProvideRelationshipDetails {
	return getProvideRelationshipDetails(ctx, clientIdA, clientIdB, false)
}

// GetProvideRelationshipDetails with each end's facts for §8.10's contract
// gate, SourceAcl and DestinationAcl, in the same single query: no query is
// added (R-ACL-8; this path is the hotspot subscription_model.go warns about).
// Each end's subject is resolved in the statement, its binding, owner row,
// roles and principal read by its primary keys, and the hosted mark by
// proxy_device_config's client index. A binary that does not link MG0, MG1 and
// MG2 has no such tables or column, so it reads what GetProvideRelationshipDetails
// reads and leaves both ends nil.
func GetProvideRelationshipDetailsWithAcl(ctx context.Context, clientIdA server.Id, clientIdB server.Id) ProvideRelationshipDetails {
	return getProvideRelationshipDetails(ctx, clientIdA, clientIdB, true)
}

// The facts one end's columns read, for networkClientAclEndColumns' order.
type provideRelationshipAclScan struct {
	subjectClientId *server.Id
	sidecarId       *server.Id
	memberId        *server.Id
	tagged          bool
	ephemeral       bool
	strictExp       bool
	aclEnforcing    bool
	hosted          bool
	principal       string
	roles           []string
}

// The scan's destinations, in the columns' order.
func (self *provideRelationshipAclScan) destinations() []any {
	return []any{
		&self.subjectClientId,
		&self.sidecarId,
		&self.memberId,
		&self.tagged,
		&self.ephemeral,
		&self.strictExp,
		&self.aclEnforcing,
		&self.hosted,
		&self.principal,
		&self.roles,
	}
}

// The end, for a client the query found in networkId.
func (self *provideRelationshipAclScan) end(networkId *server.Id) *ProvideRelationshipAclEnd {
	if networkId == nil {
		return nil
	}
	return &ProvideRelationshipAclEnd{
		NetworkId:       *networkId,
		SubjectClientId: self.subjectClientId,
		SidecarId:       self.sidecarId,
		MemberId:        self.memberId,
		Tagged:          self.tagged,
		Ephemeral:       self.ephemeral,
		StrictExp:       self.strictExp,
		AclEnforcing:    self.aclEnforcing,
		Hosted:          self.hosted,
		Roles:           self.roles,
		Principal:       self.principal,
	}
}

// One end's columns for the contract gate, the end's network_client aliased
// x, in provideRelationshipAclScan's order. The subject is the backfill's
// rule without its parent step (GetNetworkClientAclSubject): the stored
// subject, else the client itself when it is top-level or bound. A subject
// that is no client of x's network reads as none.
func networkClientAclEndColumns(x string) string {
	return fmt.Sprintf(`,
				%[1]s_subject.client_id,
				%[1]s_subject.sidecar_id,
				%[1]s_subject.member_id,
				COALESCE(%[1]s_subject.tagged, false),
				COALESCE(%[1]s_subject.ephemeral, false),
				COALESCE(%[1]s_subject.strict_exp, false),
				COALESCE(%[1]s_subject.acl_enforcing, false),
				EXISTS (
					SELECT 1 FROM proxy_device_config
					WHERE proxy_device_config.client_id IN (%[1]s.client_id, %[1]s.source_client_id, %[1]s_subject.client_id)
				),
				COALESCE(%[1]s_subject.principal, ''),
				ARRAY(
					SELECT network_client_role.role FROM network_client_role
					WHERE network_client_role.client_id = %[1]s_subject.client_id
					ORDER BY network_client_role.role
				)`, x)
}

// The join networkClientAclEndColumns reads: the subject's row, binding and
// owner row in one LATERAL subquery whose WHERE pins the subject's primary
// key and that cannot be flattened, so every lookup is one index probe
// whatever the planner estimates of the rows around it. A plain join on the
// computed subject, or a lateral one it could pull up, let it hash all of
// network_client and sidecar_identity_binding.
func networkClientAclEndJoins(x string) string {
	return fmt.Sprintf(`
			LEFT JOIN LATERAL (
				SELECT
					subject.client_id,
					subject.principal,
					subject_bound.sidecar_id,
					subject_owner.member_id,
					subject_owner.tagged,
					subject_owner.ephemeral,
					subject_owner.strict_exp,
					subject_owner.acl_enforcing
				FROM network_client subject
				LEFT JOIN sidecar_identity_binding subject_bound ON subject_bound.client_id = subject.client_id
				LEFT JOIN network_client_owner subject_owner ON subject_owner.client_id = subject.client_id
				WHERE
					subject.network_id = %[1]s.network_id AND
					subject.client_id = COALESCE(
						%[1]s.acl_subject_client_id,
						CASE
							WHEN %[1]s.source_client_id IS NULL THEN %[1]s.client_id
							WHEN EXISTS (
								SELECT 1 FROM sidecar_identity_binding bound
								WHERE bound.client_id = %[1]s.client_id
							) THEN %[1]s.client_id
						END
					)
				-- the key allows one row; the limit also keeps the planner from
				-- pulling the subquery up into a join over the whole table
				LIMIT 1
			) %[1]s_subject ON true`, x)
}

func getProvideRelationshipDetails(ctx context.Context, clientIdA server.Id, clientIdB server.Id, withAcl bool) ProvideRelationshipDetails {
	details := ProvideRelationshipDetails{
		Mode:                 ProvideModePublic,
		SourceLifecycle:      NetworkClientLifecycleMissing,
		DestinationLifecycle: NetworkClientLifecycleMissing,
		SourceOwner:          NetworkClientSourceOwnerUnknown,
		DestinationOwner:     NetworkClientSourceOwnerUnknown,
	}
	if clientIdA == clientIdB {
		details.Mode = ProvideModeNetwork
	}

	// the owner rows ride the same query's LEFT JOINs, so the marks add no query
	// (DESIGN.md 20.8); a release leg has no owner table
	readMarks := server.SidecarMg0Linked()
	markColumns := ""
	markJoins := ""
	if readMarks {
		markColumns = `,
				COALESCE(owner_a.strict_exp, false),
				COALESCE(owner_b.strict_exp, false),
				COALESCE(owner_a.declares_no_egress, false)`
		markJoins = `
			LEFT JOIN network_client_owner owner_a ON owner_a.client_id = $1
			LEFT JOIN network_client_owner owner_b ON owner_b.client_id = $2`
	}
	// the gate's facts ride the same query too, where their tables and column
	// are linked
	readAcl := withAcl && readMarks && server.SidecarMg1Linked() && server.SidecarMg2Linked()
	aclColumns := ""
	aclJoins := ""
	if readAcl {
		aclColumns = networkClientAclEndColumns("a") + networkClientAclEndColumns("b")
		aclJoins = networkClientAclEndJoins("a") + networkClientAclEndJoins("b")
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				a.network_id,
				a.active,
				a.source_client_id,
				b.network_id,
				b.active,
				b.source_client_id,
				prober.network_id,
				EXISTS (SELECT 1 FROM prober_shard_run WHERE network_id=a.network_id),
				EXISTS (SELECT 1 FROM prober_shard_run WHERE network_id=b.network_id)`+markColumns+aclColumns+`
			FROM (VALUES (true)) AS seed(value)
			LEFT JOIN network_client a ON a.client_id = $1
			LEFT JOIN network_client b ON b.client_id = $2
			LEFT JOIN prober_identity prober ON prober.singleton`+markJoins+aclJoins+`
			`,
			clientIdA,
			clientIdB,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var networkIdA *server.Id
				var activeA *bool
				var sourceClientIdA *server.Id
				var networkIdB *server.Id
				var activeB *bool
				var sourceClientIdB *server.Id
				var proberNetworkId *server.Id
				var shardA, shardB bool
				destinations := []any{
					&networkIdA,
					&activeA,
					&sourceClientIdA,
					&networkIdB,
					&activeB,
					&sourceClientIdB,
					&proberNetworkId,
					&shardA,
					&shardB,
				}
				if readMarks {
					destinations = append(
						destinations,
						&details.SourceStrictExp,
						&details.DestinationStrictExp,
						&details.SourceDeclaresNoEgress,
					)
				}
				var aclA, aclB provideRelationshipAclScan
				if readAcl {
					destinations = append(destinations, aclA.destinations()...)
					destinations = append(destinations, aclB.destinations()...)
				}
				server.Raise(result.Scan(destinations...))
				if readAcl {
					details.SourceAcl = aclA.end(networkIdA)
					details.DestinationAcl = aclB.end(networkIdB)
				}
				details.SourceNetworkId = networkIdA
				details.DestinationNetworkId = networkIdB
				details.SourceLifecycle = networkClientLifecycle(activeA, sourceClientIdA)
				details.DestinationLifecycle = networkClientLifecycle(activeB, sourceClientIdB)
				if networkIdA != nil && (proberNetworkId != nil || shardA) {
					if shardA || *networkIdA == *proberNetworkId {
						details.SourceOwner = NetworkClientSourceOwnerEgressProber
					} else {
						details.SourceOwner = NetworkClientSourceOwnerOther
					}
				}
				if networkIdB != nil && (proberNetworkId != nil || shardB) {
					if shardB || *networkIdB == *proberNetworkId {
						details.DestinationOwner = NetworkClientSourceOwnerEgressProber
					} else {
						details.DestinationOwner = NetworkClientSourceOwnerOther
					}
				}
				if networkIdA != nil && networkIdB != nil && *networkIdA == *networkIdB {
					details.Mode = ProvideModeNetwork
				}
			}
		})
	})

	return details
}

func GetProvideRelationship(ctx context.Context, clientIdA server.Id, clientIdB server.Id) ProvideMode {
	if clientIdA == clientIdB {
		return ProvideModeNetwork
	}
	return GetProvideRelationshipDetails(ctx, clientIdA, clientIdB).Mode
}

// the roles and identity principal assigned to a client at creation.
// The values have no meaning to the network.
type ClientIdentity struct {
	Roles     []string `json:"roles,omitempty"`
	Principal string   `json:"principal,omitempty"`
}

// note this shares the {pm_<clientId>} hash tag with the provide mode keys
func clientIdentityKey(clientId server.Id) string {
	return fmt.Sprintf("{pm_%s}rp", clientId)
}

func setClientIdentityCache(ctx context.Context, clientId server.Id, identity *ClientIdentity) {
	identityJson, err := json.Marshal(identity)
	if err != nil {
		return
	}
	// This optional fill can run after the client and its credential commit.
	// Even the Redis wrapper's acquisition/PING can raise on cancellation;
	// it must not discard the committed identity before its owner can retire it.
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// the identity is immutable post-create; the ttl only bounds the
			// cache -- `GetClientIdentity` refills it from the db on a miss
			r.Set(ctx, clientIdentityKey(clientId), identityJson, provideMirrorTtl)
		})
	})
}

// GetClientIdentity returns the roles and principal assigned to the client at
// creation. Redis first with a db fallback that fills the cache (the identity
// is immutable post-create). The empty identity is cached too, since most
// clients have no roles or principal.
func GetClientIdentity(ctx context.Context, clientId server.Id) (identity *ClientIdentity) {
	server.Redis(ctx, func(r server.RedisClient) {
		identityJson, _ := r.Get(ctx, clientIdentityKey(clientId)).Result()
		if identityJson == "" {
			// not in redis; fall back to the db below
			return
		}
		var identity_ ClientIdentity
		if err := json.Unmarshal([]byte(identityJson), &identity_); err == nil {
			identity = &identity_
		}
	})
	if identity != nil {
		return
	}

	identity = &ClientIdentity{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT principal FROM network_client
				WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&identity.Principal))
			}
		})

		result, err = conn.Query(
			ctx,
			`
				SELECT role FROM network_client_role
				WHERE client_id = $1
				ORDER BY role
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var role string
				server.Raise(result.Scan(&role))
				identity.Roles = append(identity.Roles, role)
			}
		})
	})
	setClientIdentityCache(ctx, clientId, identity)
	return
}

// provideMirrorTtl bounds the redis mirrors of per-client provide state (the
// provide modes list, the per-mode secret keys, and the client identity).
// The mirrors are caches over the postgres source of truth (`provide_key`,
// `network_client`/`network_client_role`). `SetProvide` rewrites them on every
// change, and a read that misses refills them from one postgres read, which a
// second read confirms (see `refillProvideMirror`; the identity read-through
// refills its own key), so
// the ttl only bounds how long an unused client's keys stay resident. A client
// provides when its settings change, not periodically: a multi-client window
// provides once when it is created, so its mirror expired 72h later while the
// window stayed active, and before the refill every contract to it read its
// modes and its secret from postgres. These keys used to have no ttl and
// accumulated without bound (millions of keys cluster-wide), which
// volatile-ttl eviction cannot touch.
const provideMirrorTtl = 72 * time.Hour

// Bounds how long an empty mode list is mirrored. A lookup that misses mirrors
// a client without keys as the empty list, which is usually a new client
// before its first provide. If that provide's mirror write fails after its
// commit while redis was also unavailable for its hold (see `SetProvide`), the
// empty list hides the new keys until it expires. The cost is one confirmed
// refill per keyless client per ttl.
const provideMirrorEmptyTtl = 1 * time.Minute

// Bounds the hold `SetProvide` places on the mirror before its commit. It
// must outlast the provide's transaction, and after a mirror write that
// failed it keeps refills off for this long while reads use postgres.
const provideMirrorHoldTtl = 5 * time.Minute

// Bounds how long `SetProvide` waits to place its hold before it commits
// without one.
const provideMirrorHoldTimeout = 5 * time.Second

func provideModesKey(clientId server.Id) string {
	return fmt.Sprintf("{pm_%s}pms", clientId)
}

func provideModeSecretKeyKey(clientId server.Id, provideMode ProvideMode) string {
	return fmt.Sprintf("{pm_%s}sk_%d", clientId, provideMode)
}

func provideMirrorHoldKey(clientId server.Id) string {
	return fmt.Sprintf("{pm_%s}hold", clientId)
}

// Every mode a client can provide, which `SetProvide` stores as sent, and the
// default mode.
var provideMirrorProvideModes = func() []ProvideMode {
	provideModes := []ProvideMode{ProvideModeDefault}
	for provideMode := range protocol.ProvideMode_name {
		provideModes = append(provideModes, ProvideMode(provideMode))
	}
	slices.Sort(provideModes)
	return provideModes
}()

// The mirror's mode list and the secret keys of every mode, in that order.
func provideMirrorKeys(clientId server.Id) []string {
	keys := []string{provideModesKey(clientId)}
	for _, provideMode := range provideMirrorProvideModes {
		keys = append(keys, provideModeSecretKeyKey(clientId, provideMode))
	}
	return keys
}

// Revocation removes the publication token in the same operation as the keys,
// so an already committed provide cannot restore them afterward.
func provideMirrorInvalidationKeys(clientId server.Id) []string {
	return append(provideMirrorKeys(clientId), provideMirrorHoldKey(clientId))
}

// Only the provide that still owns the hold may publish. Every key shares the
// client's Redis slot. Expiry or revocation of the hold also refuses a delayed
// publication; ordinary confirmed read-through then fills the current keys.
var provideMirrorPublishScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('DEL', unpack(KEYS, 2))
redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[3])
for i = 3, #KEYS do
 local argument = 4 + 2 * (i - 3)
 if ARGV[argument] == '1' then
  redis.call('SET', KEYS[i], ARGV[argument+1], 'PX', ARGV[3])
 end
end
redis.call('DEL', KEYS[1])
return 1
`)

// Places a provide's hold and clears the mirror, so that no refill writes the
// keys from before the provide and a provide whose mirror write fails leaves
// no mirror. KEYS[1] is the hold and KEYS[2..] the mirror; ARGV[1] is the
// hold token and ARGV[2] its ttl in ms.
var provideMirrorHoldScript = redis.NewScript(`
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('DEL', unpack(KEYS, 2))
return 1
`)

// MigrateProvideMode backfills the redis provide-key state from postgres for
// clients whose provide_key rows predate the redis layer. The db is the source
// of truth, so existing redis keys are overwritten.
//
// All of a client's keys share the {pm_<clientId>} hash tag and so can be
// written in a single pipeline; keys for different clients live in different
// slots and must not share a pipeline.
func MigrateProvideMode(ctx context.Context, blockSize int) {
	for b := 0; true; b += 1 {
		clientSecretKeys := map[server.Id]map[ProvideMode][]byte{}

		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					provide_key.client_id,
					provide_key.provide_mode,
					provide_key.secret_key
				FROM provide_key
				INNER JOIN (
					SELECT
						DISTINCT client_id
					FROM provide_key
					ORDER BY client_id
					LIMIT $1
					OFFSET $2
				) t ON t.client_id = provide_key.client_id
				`,
				blockSize,
				b*blockSize,
			)
			server.WithPgResult(result, err, func() {
				i := 0
				for result.Next() {
					if (i+1)%1000 == 0 {
						glog.Infof("[migrate][provide-mode][b%d][%d/]\n", b, i+1)
					}

					var clientId server.Id
					var provideMode ProvideMode
					var secretKey []byte
					server.Raise(result.Scan(&clientId, &provideMode, &secretKey))
					secretKeys, ok := clientSecretKeys[clientId]
					if !ok {
						secretKeys = map[ProvideMode][]byte{}
						clientSecretKeys[clientId] = secretKeys
					}
					secretKeys[provideMode] = secretKey
					i += 1
				}
			})
		})

		clientIds := slices.Collect(maps.Keys(clientSecretKeys))

		if len(clientIds) == 0 {
			break
		}

		out := make(chan server.Id)

		for _, clientId := range clientIds {
			go server.HandleError(func() {
				defer func() {
					select {
					case <-ctx.Done():
					case out <- clientId:
					}
				}()

				server.Redis(ctx, func(r server.RedisClient) {

					secretKeys := clientSecretKeys[clientId]

					// all keys share the {pm_<clientId>} hash tag
					pipe := r.TxPipeline()

					provideModesList := slices.Collect(maps.Keys(secretKeys))
					provideModesListJson, _ := json.Marshal(provideModesList)
					pipe.Set(ctx, provideModesKey(clientId), provideModesListJson, provideMirrorTtl)

					for provideMode, secretKey := range secretKeys {
						pipe.Set(ctx, provideModeSecretKeyKey(clientId, provideMode), secretKey, provideMirrorTtl)
					}

					_, err := pipe.Exec(ctx)
					server.Raise(err)

				})

			})

		}

		for i := range len(clientIds) {
			select {
			case <-ctx.Done():
			case <-out:
				if (i+1)%10 == 0 {
					glog.Infof("[migrate][provide-mode][b%d][%d/%d]\n", b, i+1, len(clientIds))
				}
			}
		}

		glog.Infof("[migrate][provide-mode][b%d]done (%d clients)\n", b, len(clientIds))
	}
}

// Fills a missing mirror with one postgres snapshot, the mode list and every
// secret together, and never overwrites a mirror that exists. `SetProvide`
// writes its whole mirror unconditionally after it commits, so a refill whose
// snapshot predates that commit either finds the newer list and writes
// nothing, or lands first and is replaced. While a provide holds the mirror
// it writes nothing, since its snapshot may predate the provide's commit and
// the provide's own write may fail. A removal deletes the mirror instead,
// which this script cannot tell from an expired one (see
// `refillProvideMirror`). Returns 1 when it wrote, 0 when it was held or
// another list is mirrored, and 2 when this list is: a command retried after
// its reply was lost finds its own write. KEYS[1] is the mode list, KEYS[2]
// the hold and KEYS[3..] the secrets, in the order of ARGV[3..]; ARGV[2] is
// the ttl in ms.
var provideMirrorRefillScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
	return 0
end
local provideModesListJson = redis.call('GET', KEYS[1])
if provideModesListJson then
	if provideModesListJson == ARGV[1] then
		return 2
	end
	return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
for i = 3, #KEYS do
	redis.call('SET', KEYS[i], ARGV[i], 'PX', ARGV[2])
end
return 1
`)

// Takes back one fill whose snapshot was not confirmed, unless a writer
// already replaced its mode list. KEYS[1] is the mode list and KEYS[2..] the
// secrets the fill wrote; ARGV[1] is the mode list it wrote.
var provideMirrorUnfillScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
	return 0
end
redis.call('DEL', unpack(KEYS))
return 1
`)

// Bounds the take-back of an unconfirmed fill, which runs even when the
// caller was canceled.
const provideMirrorUnfillTimeout = 5 * time.Second

// Deletes an undecodable mode list while it still holds the value read, with
// the take-back script over the mode list alone, so a list another writer
// wrote meanwhile stays. The refill that follows confirms its own fill. Best
// effort: a failure leaves the next read to try again.
func dropUndecodableProvideMirror(ctx context.Context, clientId server.Id, undecodableProvideModesListJson string) {
	glog.Infof("[ncm]provide mode mirror undecodable, replacing it from postgres\n")
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(provideMirrorUnfillScript.Run(ctx, r, []string{provideModesKey(clientId)}, undecodableProvideModesListJson).Err())
		})
	})
}

// Reads every provide key of a client in one statement. A client with no keys
// returns an empty map, which the refill mirrors as an empty mode list.
func loadProvideSecretKeys(ctx context.Context, clientId server.Id) (secretKeys map[ProvideMode][]byte) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT provide_mode, secret_key FROM provide_key
				WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			secretKeys = map[ProvideMode][]byte{}
			for result.Next() {
				var provideMode ProvideMode
				var secretKey []byte
				server.Raise(result.Scan(&provideMode, &secretKey))
				secretKeys[provideMode] = secretKey
			}
		})
	})
	return
}

// Mirrors one `loadProvideSecretKeys` snapshot when no mirror exists, so the
// next read of this client is served by redis until the ttl. The fill is
// optional: a redis failure or cancellation leaves the next read on postgres.
//
// Every removal (client reap, orphan sweep, prober shard cleanup) commits the
// delete of the keys and then deletes the mirror. A fill whose snapshot
// predates that commit but lands after the mirror delete put the removed
// client's modes and secrets back until the ttl, so a fill that may have
// written reads the keys again and keeps itself only if they are unchanged.
// A removal that commits after that read deletes the mirror after the fill
// landed. A provide holds the mirror from before its commit until its own
// write (see `SetProvide`), and a fill whose read comes after a provide's
// commit sees the new keys, so a stale fill cannot outlive a provide whose
// write fails. Every fill is confirmed, the empty list too, and the empty
// list carries the short `provideMirrorEmptyTtl`. A fill that cannot be
// confirmed is taken back, and the next read refills.
func refillProvideMirror(ctx context.Context, clientId server.Id, secretKeys map[ProvideMode][]byte) {
	provideModes := slices.Sorted(maps.Keys(secretKeys))
	ttl := provideMirrorTtl
	if provideModes == nil {
		// `[]`, not `null`: an empty list is a cached "provides nothing"
		provideModes = []ProvideMode{}
		ttl = provideMirrorEmptyTtl
	}
	provideModesListJson, err := json.Marshal(provideModes)
	if err != nil {
		return
	}
	// the mirror this fill writes, and the same with the hold for the fill
	keys := []string{provideModesKey(clientId)}
	fillKeys := []string{provideModesKey(clientId), provideMirrorHoldKey(clientId)}
	fillArgs := []any{provideModesListJson, ttl.Milliseconds()}
	for _, provideMode := range provideModes {
		keys = append(keys, provideModeSecretKeyKey(clientId, provideMode))
		fillKeys = append(fillKeys, provideModeSecretKeyKey(clientId, provideMode))
		fillArgs = append(fillArgs, secretKeys[provideMode])
	}
	// whether this fill may have written, including a lost reply
	filled := false
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// all keys share the {pm_<clientId>} hash tag (one slot)
			fillResult, err := provideMirrorRefillScript.Run(ctx, r, fillKeys, fillArgs...).Int64()
			filled = err != nil || fillResult != 0
		})
	})
	if !filled {
		return
	}
	confirmProvideMirror(ctx, clientId, secretKeys, keys, provideModesListJson)
}

// Best-effort holds can fail during a Redis outage. Confirm every write that
// may have landed, including a lost reply, so an old successful token cannot
// publish over a newer commit whose hold failed. Taking back a same-mode newer
// mirror is harmless: a confirmed read-through restores its current secrets.
func confirmProvideMirror(ctx context.Context, clientId server.Id, secretKeys map[ProvideMode][]byte, keys []string, provideModesListJson []byte) {
	confirmed := false
	server.HandleError(func() {
		confirmed = maps.EqualFunc(loadProvideSecretKeys(ctx, clientId), secretKeys, bytes.Equal)
	})
	if confirmed {
		return
	}
	unfillCtx, unfillCancel := context.WithTimeout(context.WithoutCancel(ctx), provideMirrorUnfillTimeout)
	defer unfillCancel()
	server.HandleError(func() {
		server.Redis(unfillCtx, func(r server.RedisClient) {
			_ = provideMirrorUnfillScript.Run(unfillCtx, r, keys, provideModesListJson).Err()
		})
	})
}

// The client's provide modes, from the Redis mirror when it holds a decodable
// list, else from the keys in postgres, which also refill the mirror. A mirror
// that cannot be decoded is replaced from postgres by the read that finds it.
func GetProvideModes(ctx context.Context, clientId server.Id) (provideModes map[ProvideMode]bool, returnErr error) {
	provideModesListJson := ""
	server.Redis(ctx, func(r server.RedisClient) {
		// a failed read is a missing mirror: the db below answers
		provideModesListJson, _ = r.Get(ctx, provideModesKey(clientId)).Result()
	})
	provideModes = provideModesFromMirror(ctx, clientId, provideModesListJson)
	return
}

// The provide modes a mirror holds, and whether it held a decodable list. An
// empty read holds none.
func decodeProvideModesMirror(provideModesListJson string) (map[ProvideMode]bool, bool) {
	if provideModesListJson == "" {
		return nil, false
	}
	var provideModesList []ProvideMode
	if err := json.Unmarshal([]byte(provideModesListJson), &provideModesList); err != nil {
		return nil, false
	}
	provideModes := map[ProvideMode]bool{}
	for _, provideMode := range provideModesList {
		provideModes[provideMode] = true
	}
	return provideModes, true
}

// The provide modes a mirror read returned: the decoded list, or for an
// empty read or an undecodable list, the keys in postgres, which also refill
// the mirror. Raises when postgres does.
func provideModesFromMirror(ctx context.Context, clientId server.Id, provideModesListJson string) map[ProvideMode]bool {
	if provideModes, ok := decodeProvideModesMirror(provideModesListJson); ok {
		return provideModes
	}
	if provideModesListJson != "" {
		// An undecodable mirror would stay for its ttl, since the refill never
		// overwrites a mirror, and every read of it would go to postgres. Drop
		// it while it still holds the value read, then refill from postgres
		// below.
		dropUndecodableProvideMirror(ctx, clientId, provideModesListJson)
	}

	// the redis mirror carries a ttl (provideMirrorTtl), so this db fallback
	// is load-bearing for idle clients whose keys expired, not just for
	// provide_key rows older than the redis layer. It refills the mirror so
	// only the first read after an expiry reaches postgres.
	secretKeys := loadProvideSecretKeys(ctx, clientId)
	refillProvideMirror(ctx, clientId, secretKeys)
	provideModes := map[ProvideMode]bool{}
	for provideMode := range secretKeys {
		provideModes[provideMode] = true
	}
	return provideModes
}

func GetProvideSecretKey(
	ctx context.Context,
	clientId server.Id,
	provideMode ProvideMode,
) (secretKey []byte, returnErr error) {
	// The mode list is read with the secret: `SetProvide` and the refill write
	// both together, so a list without this mode means postgres has no key.
	provideModesListed := false
	provideModeListed := false
	undecodableProvideModesListJson := ""
	server.Redis(ctx, func(r server.RedisClient) {
		// both keys share the {pm_<clientId>} hash tag (one slot)
		values, err := r.MGet(ctx, provideModeSecretKeyKey(clientId, provideMode), provideModesKey(clientId)).Result()
		if err != nil || len(values) != 2 {
			// unavailable; fall back to the db below
			return
		}
		if secretKeyStr, _ := values[0].(string); secretKeyStr != "" {
			secretKey = []byte(secretKeyStr)
			return
		}
		if provideModesListJson, _ := values[1].(string); provideModesListJson != "" {
			var provideModesList []ProvideMode
			if json.Unmarshal([]byte(provideModesListJson), &provideModesList) == nil {
				provideModesListed = true
				provideModeListed = slices.Contains(provideModesList, provideMode)
			} else {
				undecodableProvideModesListJson = provideModesListJson
			}
		}
	})
	if secretKey != nil {
		return
	}
	if provideModesListed && !provideModeListed {
		returnErr = fmt.Errorf("Provide secret key not set.")
		return
	}

	// the redis mirror carries a ttl (provideMirrorTtl), so this db fallback
	// is load-bearing for idle clients whose keys expired, not just for
	// provide_key rows older than the redis layer. It refills the whole
	// mirror when the mode list is missing too; a listed mode whose secret
	// alone is missing reads postgres until its list expires. An undecodable
	// list is dropped first, as in GetProvideModes, or the refill could never
	// replace it.
	if undecodableProvideModesListJson != "" {
		dropUndecodableProvideMirror(ctx, clientId, undecodableProvideModesListJson)
	}
	secretKeys := loadProvideSecretKeys(ctx, clientId)
	if !provideModesListed {
		refillProvideMirror(ctx, clientId, secretKeys)
	}
	if secretKey = secretKeys[provideMode]; secretKey == nil {
		returnErr = fmt.Errorf("Provide secret key not set.")
	}

	return
}

// GetClientTlsCertificateAndSignature returns the published TLS cert chain
// (concatenated PEM, leaf first) and the client's Ed25519 signature over it.
// Either may be nil: not-published yields both nil; a client pre-dating
// client-key signing yields a cert and nil signature.
func GetClientTlsCertificateAndSignature(
	ctx context.Context,
	clientId server.Id,
) (tlsCertificatePem []byte, clientKeySignedTlsCertificate []byte, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					tls_certificate_pem,
					client_key_signed_tls_certificate
				FROM client_tls_certificate
				WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&tlsCertificatePem, &clientKeySignedTlsCertificate))
			}
		})
	})
	return
}

// SetClientTlsCertificateWithSignature stores the PEM cert chain and the
// client's signature over it (by its long-lived identity key), published via
// `EncryptedKey`. An empty/nil chain clears both. A non-empty chain with a nil
// signature is allowed (older clients that don't sign yet).
func SetClientTlsCertificateWithSignature(
	ctx context.Context,
	clientId server.Id,
	tlsCertificatePem []byte,
	clientKeySignedTlsCertificate []byte,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		if 0 < len(tlsCertificatePem) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO client_tls_certificate (
					client_id,
					tls_certificate_pem,
					client_key_signed_tls_certificate,
					set_time
				) VALUES ($1, $2, $3, $4)
				ON CONFLICT (client_id) DO UPDATE
				SET tls_certificate_pem = EXCLUDED.tls_certificate_pem,
				    client_key_signed_tls_certificate = EXCLUDED.client_key_signed_tls_certificate,
				    set_time = EXCLUDED.set_time
				`,
				clientId,
				tlsCertificatePem,
				clientKeySignedTlsCertificate,
				server.NowUtc(),
			))
		} else {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM client_tls_certificate
				WHERE client_id = $1
				`,
				clientId,
			))
		}
	})
}

// The writes that take a client's stored provide keys to a provided key set.
type provideKeyDifference struct {
	// stored and not provided
	removedProvideModes []ProvideMode
	// provided and not stored, or stored with another secret
	writeSecretKeys map[ProvideMode][]byte
}

func newProvideKeyDifference(storedSecretKeys map[ProvideMode][]byte, secretKeys map[ProvideMode][]byte) *provideKeyDifference {
	difference := &provideKeyDifference{
		writeSecretKeys: map[ProvideMode][]byte{},
	}
	for provideMode := range storedSecretKeys {
		if _, ok := secretKeys[provideMode]; !ok {
			difference.removedProvideModes = append(difference.removedProvideModes, provideMode)
		}
	}
	slices.Sort(difference.removedProvideModes)
	for provideMode, secretKey := range secretKeys {
		if storedSecretKey, ok := storedSecretKeys[provideMode]; !ok || !bytes.Equal(storedSecretKey, secretKey) {
			difference.writeSecretKeys[provideMode] = secretKey
		}
	}
	return difference
}

func (self *provideKeyDifference) empty() bool {
	return len(self.removedProvideModes) == 0 && len(self.writeSecretKeys) == 0
}

// Provides of an inactive client, refused because its deactivation deleted its
// keys. The provide is the client's own message, so only V(1) logs one.
var provideInactiveClientRefusals = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "provide",
	Name:      "inactive_client_refusals_total",
	Help:      "Provide messages refused because the client is inactive",
})

func init() {
	prometheus.MustRegister(provideInactiveClientRefusals)
}

// Writes only the difference between the stored keys and the provided set, in
// one read committed transaction. A client announces its keys again on every
// connection, so most provides change nothing and write no provide_key row.
//
// Provides of one client take a transaction advisory lock first, so each reads
// the keys the one before it committed, and the last to commit wins. Each
// provide locks the client row FOR KEY SHARE, which conflicts with the FOR
// UPDATE of a deactivation, which deletes the keys: the provide commits first
// and the deactivation deletes its keys, or it finds the client inactive and
// writes nothing. A client without a row is written as before; the orphan
// sweep removes its keys.
// The mirror token is placed under those locks and checked atomically on
// publication, so a delayed post cannot replace a newer set or revocation.
//
// Every applied provide still records a provide_key_change row, changed or
// not: the announce loop counts each as a provide change for reliability
// (connect/transport_announce.go), and that policy is not a key write.
//
// A provide that removes the Public key deletes the client's probed egress
// row (provider_egress_location) in the same transaction: the prober probes
// only Public providers, and a provider that stops providing keeps no egress.
//
// It declares no capabilities; see SetProvideWithCapabilities.
func SetProvide(
	ctx context.Context,
	clientId server.Id,
	secretKeys map[ProvideMode][]byte,
) {
	SetProvideWithCapabilities(ctx, clientId, secretKeys, ProvideCapabilities{})
}

// SetProvide that also records the capabilities the provide declares
// (provide_capability_model.go), in the same transaction and under the same
// locks, so the last provide to commit also wins the declaration. Only a
// provide that registers a Public or Network key, the keys discovery offers a
// provider for, touches the declaration: one that declares a capability writes
// the client's row when it differs, and one that declares none deletes it. A
// provide with neither key, as a window client's return-traffic provide,
// writes nothing there, so most provides add no write. Discovery reads no
// declaration (provide_capability_model.go): a provider counts as post-quantum
// only with a probe's evidence. The provider's next provide with such a key
// replaces or deletes its row.
func SetProvideWithCapabilities(
	ctx context.Context,
	clientId server.Id,
	secretKeys map[ProvideMode][]byte,
	capabilities ProvideCapabilities,
) {
	var inactive bool

	// The mirror is written after the commit, and that write can fail (redis
	// unavailable, or the caller canceled). Before the commit, hold the mirror
	// and clear it, so a failed write leaves no mirror and reads use postgres,
	// rather than the mirror from before this provide, such as the empty list
	// a lookup caches before a new client's first provide. The hold keeps
	// refills, whose snapshot may predate the commit, from filling until the
	// write below releases it or it expires. Placing it is best effort: the
	// provide still commits when redis is unavailable, since postgres is the
	// source of truth and a client does not resend an in-band provide that
	// failed. A stale empty list then lasts at most `provideMirrorEmptyTtl`.
	holdToken := server.NewId().String()
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried on a transient error
		inactive = false

		changeTime := server.NowUtc()

		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('provide_key/' || $1::uuid::text, 0))`,
			clientId,
		))

		// Even an unchanged provide publishes. Lock its active row and place
		// its token under the advisory lock, in PostgreSQL commit order.
		var active bool
		err := tx.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1 FOR KEY SHARE`, clientId).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) {
			active = true
		} else {
			server.Raise(err)
		}
		if !active {
			inactive = true
			return
		}
		func() {
			holdCtx, holdCancel := context.WithTimeout(ctx, provideMirrorHoldTimeout)
			defer holdCancel()
			server.HandleError(func() {
				server.Redis(holdCtx, func(r server.RedisClient) {
					holdKeys := append([]string{provideMirrorHoldKey(clientId)}, provideMirrorKeys(clientId)...)
					server.Raise(provideMirrorHoldScript.Run(holdCtx, r, holdKeys, holdToken, provideMirrorHoldTtl.Milliseconds()).Err())
				})
			})
		}()

		// read committed: this read sees the keys of a provide that held the
		// lock before this one
		storedSecretKeys := map[ProvideMode][]byte{}
		result, err := tx.Query(
			ctx,
			`
			SELECT provide_mode, secret_key FROM provide_key
			WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var provideMode ProvideMode
				var secretKey []byte
				server.Raise(result.Scan(&provideMode, &secretKey))
				storedSecretKeys[provideMode] = secretKey
			}
		})

		difference := newProvideKeyDifference(storedSecretKeys, secretKeys)
		if !difference.empty() {
			if 0 < len(difference.removedProvideModes) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					DELETE FROM provide_key
					WHERE client_id = $1 AND provide_mode = ANY($2::int[])
					`,
					clientId,
					difference.removedProvideModes,
				))
				// a provider that stops providing publicly keeps no probed
				// egress: its location, keyed egress, class and carrier go
				// with its Public key (owner 2026-12-12), rather than at
				// their retention
				if slices.Contains(difference.removedProvideModes, ProvideModePublic) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`DELETE FROM provider_egress_location WHERE client_id = $1`,
						clientId,
					))
				}
			}
			if 0 < len(difference.writeSecretKeys) {
				server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
					for provideMode, secretKey := range difference.writeSecretKeys {
						batch.Queue(
							`
							INSERT INTO provide_key (
								client_id,
								provide_mode,
								secret_key
							)
							VALUES ($1, $2, $3)
							ON CONFLICT (client_id, provide_mode) DO UPDATE
							SET secret_key = EXCLUDED.secret_key
							`,
							clientId,
							provideMode,
							secretKey,
						)
					}
				})
			}
		}
		_, providePublic := secretKeys[ProvideModePublic]
		_, provideNetwork := secretKeys[ProvideModeNetwork]
		if providePublic || provideNetwork {
			if capabilities == (ProvideCapabilities{}) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					DELETE FROM provide_capability
					WHERE client_id = $1
					`,
					clientId,
				))
			} else {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					INSERT INTO provide_capability (
						client_id,
						post_quantum_encryption,
						change_time
					) VALUES ($1, $2, $3)
					ON CONFLICT (client_id) DO UPDATE
					SET
						post_quantum_encryption = EXCLUDED.post_quantum_encryption,
						change_time = EXCLUDED.change_time
					WHERE
						provide_capability.post_quantum_encryption IS DISTINCT FROM EXCLUDED.post_quantum_encryption
					`,
					clientId,
					capabilities.PostQuantumEncryption,
					changeTime,
				))
			}
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO provide_key_change (
				client_id,
				change_time
			) VALUES ($1, $2)
			`,
			clientId,
			changeTime,
		))

		// Public re-entry must not wait for the next fleet reliability rollup.
		updateProviderUrlProbeEligibilityForClient(ctx, tx, clientId)

	}, server.TxReadCommitted)

	if inactive {
		provideInactiveClientRefusals.Inc()
		if glog.V(1) {
			glog.Infof("[ncm][%s]provide refused: the client is inactive\n", clientId)
		}
		return
	}

	publishProvideMirror(ctx, clientId, holdToken, secretKeys)
	refreshNetworkPeerProvideModes(ctx, clientId)
}

// Publish and confirm outside both the PostgreSQL transaction and the Redis
// callback, so validation never acquires a second connection of either pool.
func publishProvideMirror(ctx context.Context, clientId server.Id, holdToken string, secretKeys map[ProvideMode][]byte) {
	provideModesList := slices.Sorted(maps.Keys(secretKeys))
	provideModesListJson, _ := json.Marshal(provideModesList)
	ttl := provideMirrorTtl
	if len(provideModesList) == 0 {
		ttl = provideMirrorEmptyTtl
	}
	keys := []string{provideMirrorHoldKey(clientId), provideModesKey(clientId)}
	args := []any{holdToken, provideModesListJson, ttl.Milliseconds()}
	allModes := append(slices.Clone(provideMirrorProvideModes), provideModesList...)
	slices.Sort(allModes)
	for _, provideMode := range slices.Compact(allModes) {
		keys = append(keys, provideModeSecretKeyKey(clientId, provideMode))
		secretKey, exists := secretKeys[provideMode]
		present := 0
		if exists {
			present = 1
		}
		args = append(args, present, secretKey)
	}
	var published int64
	var publishErr error
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			published, publishErr = provideMirrorPublishScript.Run(ctx, r, keys, args...).Int64()
		})
	}, func(err error) { publishErr = err })
	if published != 0 || publishErr != nil {
		confirmProvideMirror(ctx, clientId, secretKeys, keys[1:], provideModesListJson)
	}
	server.Raise(publishErr)
}

// Every connected client's announce loop calls this on each sync. The count is
// one statement, so it runs without a transaction: BEGIN and COMMIT would add
// two round trips during which its pooled server sits idle in transaction.
// The modes come from GetProvideModes, which replaces a provide mode mirror
// that cannot be decoded from the keys in postgres. Discarding its error used
// to report a providing client as providing nothing, which removed its live
// connection from the provider gauge and skipped its reliability stats. A
// failed read raises, as the change count does.
func GetProvideKeyChanges(
	ctx context.Context,
	clientId server.Id,
	minTime time.Time,
) (
	changedCount int,
	provideModes map[ProvideMode]bool,
) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				COUNT(*) AS changed_count
			FROM provide_key_change
			WHERE
				client_id = $1 AND
				$2 <= change_time
			`,
			clientId,
			minTime,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&changedCount))
			}
		})
	})

	provideModes, err := GetProvideModes(ctx, clientId)
	server.Raise(err)

	return
}

func RemoveOldProvideKeyChanges(ctx context.Context, minTime time.Time) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM provide_key_change
			WHERE change_time < $1
			`,
			minTime.UTC(),
		))
	})
}

// Whether an address is a URnetwork exit: a provider's open connection holds
// it, read through network_client_connection_connected_client_address_hash,
// which holds open connections only. Only a provider's connection records its
// address hash (network_client_connection_address.go); the provide key check
// also leaves out a row an earlier release wrote for a client that does not
// provide.
const networkClientAddressExitSql = `
	SELECT true FROM network_client_connection
	WHERE
		client_address_hash = $1 AND
		connected AND
		EXISTS (
			SELECT 1 FROM provide_key
			WHERE
				provide_key.client_id = network_client_connection.client_id AND
				provide_key.provide_mode = ANY($2::int[])
		)
	LIMIT 1
`

// IsIpNetworkExit is whether clientIp is a URnetwork exit: whether a client
// that provides (Public or Network) is connected from its network (the /29 or
// /56 server.ClientIpHash keys). /my-ip-info's connected_to_network (owner,
// 2026-12-10): a client that does not provide leaves no address on the server,
// so the answer is never about a consumer's address.
func IsIpNetworkExit(
	ctx context.Context,
	clientIp string,
) bool {
	addressHash, err := server.ClientIpHash(clientIp)
	if err != nil {
		return false
	}

	connected := false

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			networkClientAddressExitSql,
			addressHash[:],
			[]ProvideMode{ProvideModePublic, ProvideModeNetwork},
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&connected))
			}
		})
	})

	return connected

}

// `ConnectNetworkClient` refreshes `network_client.auth_time` at most once per
// this interval. auth_time is the key of the reap partial indexes
// (`network_client_idle_top_level_auth_time`,
// `network_client_child_reap_auth_time`), so every auth_time write is a
// non-HOT update that maintains all of network_client's ~10 indexes -- and the
// per-connection refresh is the highest-frequency write on the table. Its
// consumers are coarse retention thresholds (`TopLevelClientIdleExpiration`
// 30d, `NetworkClientReapAfterDeactivate` 30d), so sub-hour freshness buys
// nothing: skip the write entirely while auth_time is fresh.
const clientAuthTimeRefreshMinInterval = time.Hour

// The auth_time values a connect's refresh left in place, as the database
// reported them, with the client's source client.
type clientAuthTimeRefresh struct {
	clientId       server.Id
	authTime       *time.Time
	parentClientId *server.Id
	parentAuthTime *time.Time
}

// A client's source client as a refresh found it: a top-level client has
// none.
type clientAuthParent struct {
	parentClientId server.Id
	hasParent      bool
}

// Process-local knowledge of auth_time values the database reported after a
// committed connect, so a later connect of a client whose own and parent rows
// this process knows are fresh skips the refresh statement. auth_time only
// moves forward (every write sets the writer's now, and the refresh writes
// only a stale row), so a recorded value is never later than the row's, and a
// skip happens only where the refresh's predicate would match nothing.
// source_client_id never changes once a client exists.
type clientAuthTimeGate struct {
	authTimes *boundedClientMap[time.Time]
	parents   *boundedClientMap[clientAuthParent]
}

func newClientAuthTimeGate(maxCount int64) *clientAuthTimeGate {
	return &clientAuthTimeGate{
		authTimes: newBoundedClientMap[time.Time](maxCount),
		parents:   newBoundedClientMap[clientAuthParent](maxCount),
	}
}

// Whether a refresh at connectTime would match no row: the client's and its
// source client's recorded auth_time are both within the refresh interval.
func (self *clientAuthTimeGate) KnownFresh(clientId server.Id, connectTime time.Time) bool {
	if !self.knownFreshAuthTime(clientId, connectTime) {
		return false
	}
	parent, ok := self.parents.Load(clientId)
	if !ok {
		return false
	}
	return !parent.hasParent || self.knownFreshAuthTime(parent.parentClientId, connectTime)
}

func (self *clientAuthTimeGate) knownFreshAuthTime(clientId server.Id, connectTime time.Time) bool {
	authTime, ok := self.authTimes.Load(clientId)
	return ok && connectTime.Sub(authTime) < clientAuthTimeRefreshMinInterval
}

// Records what a committed refresh reported.
func (self *clientAuthTimeGate) Record(refresh *clientAuthTimeRefresh) {
	if refresh.authTime == nil {
		return
	}
	self.authTimes.Store(refresh.clientId, *refresh.authTime)
	if refresh.parentClientId == nil {
		self.parents.Store(refresh.clientId, clientAuthParent{})
		return
	}
	self.parents.Store(refresh.clientId, clientAuthParent{parentClientId: *refresh.parentClientId, hasParent: true})
	if refresh.parentAuthTime != nil {
		self.authTimes.Store(*refresh.parentClientId, *refresh.parentAuthTime)
	}
}

// Forgets every recorded value.
func (self *clientAuthTimeGate) Reset() {
	self.authTimes.Clear()
	self.parents.Clear()
}

// clients recorded per process, about 45 minutes of one process's connects; a
// clear costs one refresh statement per client
const clientAuthTimeGateMaxCount = 32_768

var clientAuthTimes = newClientAuthTimeGate(clientAuthTimeGateMaxCount)

// Testing_ResetClientAuthTimeGate forgets the auth_time values this process
// recorded, for a test that moves auth_time backward, which nothing else does.
func Testing_ResetClientAuthTimeGate() {
	clientAuthTimes.Reset()
}

// GET /auth/refresh's auth_time refresh for a strict_exp bearer (§18.8's cost
// row; plan-SDK-http-only-idle-reap, QD-224). An HTTPS-only client, a page
// Worker or a rung 3 host, never connects, so without this its auth_time stays
// at its mint and the idle sweep (RemoveDisconnectedNetworkClients) marks it
// inactive 30 days on, however often it polls and refreshes. It is the connect
// path's statement under the connect path's one-hour gate, so it also moves the
// client's source client, and a refresh at 40-50% of a 7-day token costs one
// narrow write per client per 3 days. No poll writes network_client. A failed
// write returns its error and changes nothing, and the caller's refresh stands:
// the next refresh writes it.
func RefreshStrictExpClientAuthTime(ctx context.Context, clientId server.Id, refreshTime time.Time) (returnErr error) {
	if clientAuthTimes.KnownFresh(clientId, refreshTime) {
		return nil
	}
	var refresh *clientAuthTimeRefresh
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			refresh = refreshClientAuthTimesInTx(ctx, tx, clientId, refreshTime)
		}, server.TxReadCommitted)
	}); r != nil {
		return fmt.Errorf("auth_time refresh: %v", r)
	}
	// recorded only once committed, as a connect's is
	if refresh != nil {
		clientAuthTimes.Record(refresh)
	}
	return nil
}

// Refreshes the client's auth_time and its source client's in one statement,
// each only when at least `clientAuthTimeRefreshMinInterval` stale, and
// returns each row's auth_time afterward. A missing client returns nil.
func refreshClientAuthTimesInTx(ctx context.Context, tx server.PgTx, clientId server.Id, connectTime time.Time) (refresh *clientAuthTimeRefresh) {
	result, err := tx.Query(
		ctx,
		`
			WITH client AS (
				SELECT client_id, source_client_id, auth_time
				FROM network_client
				WHERE client_id = $1
			),
			client_refresh AS (
				UPDATE network_client
				SET auth_time = $2
				FROM client
				WHERE
					network_client.client_id = client.client_id AND
					network_client.auth_time < $3
				RETURNING network_client.auth_time
			),
			parent_refresh AS (
				UPDATE network_client
				SET auth_time = $2
				FROM client
				WHERE
					network_client.client_id = client.source_client_id AND
					network_client.auth_time < $3
				RETURNING network_client.auth_time
			)
			SELECT
				COALESCE((SELECT auth_time FROM client_refresh), client.auth_time),
				client.source_client_id,
				COALESCE((SELECT auth_time FROM parent_refresh), parent.auth_time)
			FROM client
			LEFT JOIN network_client AS parent ON parent.client_id = client.source_client_id
		`,
		clientId,
		connectTime,
		connectTime.Add(-clientAuthTimeRefreshMinInterval),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			refresh = &clientAuthTimeRefresh{clientId: clientId}
			server.Raise(result.Scan(&refresh.authTime, &refresh.parentClientId, &refresh.parentAuthTime))
		}
	})
	return
}

// a client_id can have multiple connections to the platform
// each connection forms a transmit for the resident transport
// there is one resident transport
// if connect to the resident transport fails,
// attempt claim local resident and start resident locally
// if attempt claim fails, connect to the next (repeat until a successful connection)

// returns a connection_id
//
// The connection is recorded as a legacy, family-agnostic transport (intent
// 0), which the reliability aggregation counts as proof of v4. A
// family-pinned transport records its declared family through
// ConnectNetworkClientWithIpFamily. Both record the connection as a
// provider's, with its address facts (network_client_connection_address.go);
// a transport connects through ConnectNetworkClientWithOptions, which records
// them only for a client that provides.
func ConnectNetworkClient(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
) (
	connectionId server.Id,
	clientIp string,
	clientPort int,
	clientIpHash [32]byte,
	err error,
) {
	return ConnectNetworkClientWithIpFamily(ctx, clientId, clientAddress, handlerId, 0)
}

// ConnectNetworkClientWithIpFamily is ConnectNetworkClient with the address
// family the transport declared it intends to prove: 0 (legacy), 4 or 6. The
// observed family is derived here from the client address and stored beside
// the intent; see ConnectionProvenIpFamily for how the pair is judged.
// The endpoint and shard locks retain the original session cut through commit.
// Read committed observes the head after an endpoint wait instead of replaying
// the whole admission because its pre-wait snapshot became stale.
// Transport callers pass their authenticated network so a late handshake is
// ordered with disposable probe-account teardown, even after client deletion.
func ConnectNetworkClientWithIpFamily(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
	ipFamilyIntent int,
	authenticatedNetworkIds ...server.Id,
) (
	connectionId server.Id,
	clientIp string,
	clientPort int,
	clientIpHash [32]byte,
	err error,
) {
	if _, clientPort, err = server.SplitClientAddress(clientAddress); err != nil {
		return
	}
	connectionId, clientIp, clientIpHash, err = ConnectNetworkClientWithOptions(
		ctx,
		clientId,
		clientAddress,
		handlerId,
		&ConnectNetworkClientOptions{
			IpFamilyIntent:          ipFamilyIntent,
			Providing:               true,
			AuthenticatedNetworkIds: authenticatedNetworkIds,
		},
	)
	return
}

// ConnectNetworkClientWithOptions records a connection, with the address facts
// of a client that provides as it connects (options.Providing) and none for
// one that does not (network_client_connection_address.go): its row then
// keeps the connection's client, handler, host, service, block, times and
// extender, and the client's row that it has connected and, for a device, the
// price tier of the address. The address and its port are never stored;
// clientIp and clientIpHash are returned for the caller to hold in memory.
func ConnectNetworkClientWithOptions(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
	options *ConnectNetworkClientOptions,
) (
	connectionId server.Id,
	clientIp string,
	clientIpHash [32]byte,
	err error,
) {
	clientIp, _, err = server.SplitClientAddress(clientAddress)
	ctx = providerWorkSessionContext(ctx)
	if err != nil {
		return
	}

	clientIpHash, err = server.ClientIpHash(clientIp)
	if err != nil {
		return
	}

	// ClientIpHash parsed the ip above, so this is always 4 or 6 here
	ipVersion := 0
	// the extender this connection arrived through, null when the caller
	// address is not an active extender address (connect/EXTENDER.md J1)
	var extenderId *server.Id
	if addr, parseErr := netip.ParseAddr(clientIp); parseErr == nil {
		ipVersion = server.IpVersionForAddr(addr)
		if activeExtenderId, found := ActiveExtenderIdForAddress(addr); found {
			extenderId = &activeExtenderId
		}
	}
	ipFamilyIntent := normalizeIpFamilyIntent(options.IpFamilyIntent)
	authenticatedNetworkIds := options.AuthenticatedNetworkIds

	var expectedLatencyMillis int
	var priceTier *string
	if ipInfo, err := server.GetIpInfoFromString(clientIp); err == nil {
		expectedLatencyMillis = connectionExpectedLatencyMillis(ipInfo)
		priceTier = ConnectionPriceTier(ipInfo)
	}

	// a client that does not provide: no address facts
	var addressHash []byte
	if options.Providing {
		addressHash = clientIpHash[:]
	} else {
		ipVersion = 0
		ipFamilyIntent = 0
		expectedLatencyMillis = 0
	}

	connectTime := server.NowUtc()
	var authTimeRefresh *clientAuthTimeRefresh
	server.Tx(ctx, func(tx server.PgTx) {
		err = nil
		var admissionDeadline *time.Time
		for _, networkId := range authenticatedNetworkIds {
			var deadline *time.Time
			if deadline, err = lockProberShardClientAdmissionDeadlineInTx(ctx, tx, networkId); err != nil {
				return
			}
			if deadline != nil && (admissionDeadline == nil || deadline.Before(*admissionDeadline)) {
				admissionDeadline = deadline
			}
		}
		connectionId = server.NewId()
		providerWorkLockCurrentSessionMutationInTx(ctx, tx, clientId)
		// The registry fence prevents teardown, but its deadline can pass while
		// an existing connection owner holds the endpoint. Refuse before any
		// genesis, connection or original evidence write in this transaction.
		if err = validateProberShardAdmissionDeadlineInTx(ctx, tx, admissionDeadline); err != nil {
			return
		}
		providerWorkSessionGenesisInTx(ctx, tx, clientId)

		host, service, block := connectionProcessIdentity()

		// client_address_port is never written: its default stands. The
		// client's row keeps what outlives the connection, which is deleted
		// as it closes (network_client_connection_address.go): that the client
		// has connected, written at its first connect, and for a device (a
		// top-level client) the price tier of its latest connection, written
		// when it changes. A client that already holds both is not written.
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				WITH connection AS (
					INSERT INTO network_client_connection (
						client_id,
						connection_id,
						connect_time,
						connection_host,
						connection_service,
						connection_block,
						client_address_hash,
						handler_id,
						expected_latency_ms,
						ip_version,
						ip_family_intent,
						extender_id
					)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
					RETURNING client_id
				)
				UPDATE network_client
				SET
					has_connected = true,
					price_tier = CASE
						WHEN network_client.source_client_id IS NULL THEN $13::varchar(32)
						ELSE network_client.price_tier
					END
				FROM connection
				WHERE
					network_client.client_id = connection.client_id AND (
						network_client.has_connected IS NOT TRUE OR (
							network_client.source_client_id IS NULL AND
							network_client.price_tier IS DISTINCT FROM $13::varchar(32)
						)
					)
			`,
			clientId,
			connectionId,
			connectTime,
			host,
			service,
			block,
			addressHash,
			handlerId,
			expectedLatencyMillis,
			ipVersion,
			ipFamilyIntent,
			extenderId,
			priceTier,
		))
		providerWorkRetainSessionEventsInTx(ctx, tx, clientId)

		// refresh auth_time as a durable last-seen marker. connection rows are
		// retained only briefly by `RemoveDisconnectedNetworkClients`, so the
		// disconnected-client reap keys off auth_time to mean "not seen for the
		// client window" rather than "created long ago".
		// the refresh is throttled: only write when auth_time is at least
		// `clientAuthTimeRefreshMinInterval` stale (see the const for why).
		// a throttled (or missing-row) connect matches zero rows, which is fine.
		// a child's connect is also evidence its top-level identity is alive:
		// the same statement bumps the parent's auth_time under the same
		// throttle. A hosted proxy client's only platform footprint is its
		// child clients — the proxy client id itself never opens a connect
		// websocket — so without this the top-level idle deactivate
		// (`RemoveDisconnectedNetworkClients`) marks an in-use proxy inactive
		// 30 days after creation: its own row never auths, connects, or holds
		// connection rows. a top-level connect has no parent row to match.
		// a connect whose rows this process knows are fresh skips the
		// statement, which would match nothing.
		authTimeRefresh = nil
		if !clientAuthTimes.KnownFresh(clientId, connectTime) {
			authTimeRefresh = refreshClientAuthTimesInTx(ctx, tx, clientId, connectTime)
		}
	}, server.TxReadCommitted)

	if err != nil {
		return
	}
	// recorded only once committed: a rolled back refresh left the rows stale
	if authTimeRefresh != nil {
		clientAuthTimes.Record(authTimeRefresh)
	}
	// the durable connection history for the onboarding results: one
	// connect.day event per network per UTC day, deduplicated per network
	// across the fleet and written after the connection is committed, never
	// failing this connect (RecordConnectDay). Transports always pass their
	// authenticated network; a legacy caller that names none records no day.
	for _, networkId := range authenticatedNetworkIds {
		RecordConnectDay(ctx, networkId, clientId, connectTime)
	}

	return
}

// Deletes the connection's row. With a session signer configured, the exclusive
// endpoint fence orders retirement and read committed observes its current head
// after a wait. Conflicts still retry within Tx's existing bound.
// This is the transport's single final write. When it fails while the
// handler stays alive, handler expiry never reaches the row; the handler's
// connection reconcile retires it (RetireNetworkClientHandlerConnection).
// Handler expiry retires the rows of a handler whose process ended.
//
// A disconnect deletes the connection's row (deleteClosedConnectionsInTx): no
// closed connection is kept (owner, 2026-12-10). Its location, latency and
// speed rows go in the closed-connection sweep, within about a minute
// (SweepClosedConnectionDependents).
func DisconnectNetworkClient(ctx context.Context, connectionId server.Id) error {
	ctx = providerWorkSessionContext(ctx)
	var disconnectErr error

	server.Tx(ctx, func(tx server.PgTx) {
		disconnectErr = nil
		// only the session journal's signer needs the connection's client
		var originalClientId *server.Id
		if providerWorkSessionSourceFromContext(ctx) != nil {
			if err := tx.QueryRow(ctx, `SELECT client_id FROM network_client_connection WHERE connection_id=$1`, connectionId).Scan(&originalClientId); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				server.Raise(err)
			}
		}
		if originalClientId != nil {
			providerWorkLockCurrentSessionMutationInTx(ctx, tx, *originalClientId)
		}
		if deleteClosedConnectionsInTx(
			ctx,
			tx,
			`DELETE FROM network_client_connection WHERE connection_id = $1`,
			[]any{connectionId},
		) != 1 {
			disconnectErr = errors.New("Connection does not exist.")
			return
		}
		if originalClientId != nil {
			providerWorkRetainSessionEventsInTx(ctx, tx, *originalClientId)
		}
	}, server.TxReadCommitted)

	return disconnectErr
}

// The connections still marked connected under a live handler, for that
// handler's connection reconcile. The partial index
// network_client_connection_connected_handler_id bounds the read to the
// handler's open rows; closed rows are never visited.
func GetConnectedNetworkClientHandlerConnectionIds(ctx context.Context, handlerId server.Id) (connectionIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		connectionIds = nil
		result, err := conn.Query(
			ctx,
			`
				SELECT connection_id
				FROM network_client_connection
				WHERE
					handler_id = $1 AND
					connected
			`,
			handlerId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var connectionId server.Id
				server.Raise(result.Scan(&connectionId))
				connectionIds = append(connectionIds, connectionId)
			}
		})
	})
	return
}

// Disconnects a row that its live handler no longer holds, as
// DisconnectNetworkClient does, but never queues: the row itself, and with a
// session signer the shared bridge, the endpoint fence and the session head
// (providerWorkTryLockSessionMutationInTx), are each taken with a try-lock or
// SKIP LOCKED, as handler expiry takes them
// (retireNetworkClientHandlerPageInTx). Any one held elsewhere defers the row:
// deferred is true, and the caller retries it later. A queued retire held a
// pooled connection, and the caller's whole pass, for as long as the owner
// kept the fence. Only a row still connected under handlerId changes: a late
// or repeated retire never moves an earlier disconnect time, and another
// handler's row is never touched. disconnectTime is when the transport ended,
// or the retire time when the caller does not know it.
func RetireNetworkClientHandlerConnection(
	ctx context.Context,
	handlerId server.Id,
	connectionId server.Id,
	disconnectTime time.Time,
) (retired bool, deferred bool) {
	ctx = providerWorkSessionContext(ctx)

	server.Tx(ctx, func(tx server.PgTx) {
		retired = false
		deferred = false
		server.Raise(ctx.Err())
		var clientId server.Id
		err := tx.QueryRow(
			ctx,
			`
				SELECT client_id
				FROM network_client_connection
				WHERE
					connection_id = $1 AND
					handler_id = $2 AND
					connected
			`,
			connectionId,
			handlerId,
		).Scan(&clientId)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(errors.Join(err, ctx.Err()))
		if !providerWorkTryLockSessionMutationInTx(ctx, tx, clientId) {
			deferred = true
			return
		}
		// the row itself: its own transport's disconnect or another owner may
		// hold it, and a row disconnected meanwhile needs nothing
		var lockedConnectionId server.Id
		err = tx.QueryRow(
			ctx,
			`
				SELECT connection_id
				FROM network_client_connection
				WHERE
					connection_id = $1 AND
					handler_id = $2 AND
					connected
				FOR UPDATE SKIP LOCKED
			`,
			connectionId,
			handlerId,
		).Scan(&lockedConnectionId)
		if errors.Is(err, pgx.ErrNoRows) {
			var stillConnected bool
			err = tx.QueryRow(
				ctx,
				`
					SELECT EXISTS(
						SELECT 1 FROM network_client_connection
						WHERE connection_id = $1 AND handler_id = $2 AND connected
					)
				`,
				connectionId,
				handlerId,
			).Scan(&stillConnected)
			server.Raise(errors.Join(err, ctx.Err()))
			deferred = stillConnected
			return
		}
		server.Raise(errors.Join(err, ctx.Err()))
		// the row is deleted, as a disconnect deletes it
		// (deleteClosedConnectionsInTx); disconnectTime is no longer kept
		if deleteClosedConnectionsInTx(
			ctx,
			tx,
			`
				DELETE FROM network_client_connection
				WHERE
					connection_id = $1 AND
					handler_id = $2 AND
					connected
			`,
			[]any{connectionId, handlerId},
		) == 0 {
			return
		}
		retired = true
		providerWorkRetainSessionEventsInTx(ctx, tx, clientId)
	}, server.TxReadCommitted, server.OptNoRetry())

	return
}

// an inactive client is reaped this long after it was deactivated (user
// removal or the idle top-level marker), giving a notice window before the
// hard delete and its cascades. Hosted clients go sooner: retired windows a
// day after deactivation (RemoveRetiredHostedNetworkClients) and removed or
// expired proxies two days after (RemoveRetiredHostedProxyClients), since
// nothing reactivates them and a dead proxy's proxy_client row would otherwise
// stay in every proxy instance's WireGuard client set for this whole window.
const NetworkClientReapAfterDeactivate = 30 * 24 * time.Hour

// a top-level client (source_client_id IS NULL) that has not authed or
// connected for this long is abandoned: it is marked inactive, which makes
// the jwt refresh fail so the app logs the user out (see
// FindActiveClientNetwork), and the reap hard deletes it
// `NetworkClientReapAfterDeactivate` later. A returning user logs in again
// with a fresh client id. The clients of sidecar.yml's urnetwork_edge are
// never marked (owner decision 591), and no client is while the process has
// only a failed first read of the file (QD-1079): see
// RemoveDisconnectedNetworkClients.
//
// Tightened 90d -> 30d (2026-07-18). A top-level client stays active for this
// whole window, so under identity churn (a fresh device_id per login) or a
// leaking client a network accumulates a large dormant-but-active fleet. At 90d
// that reached ~8.2M active top-level clients fleet-wide (~78% idle >30d) and,
// before the recent-auth peer valve (NetworkPeersEnabled), disabled peer
// discovery for >5,000 networks. 30d ages the dormant backlog out sooner while
// still letting a monthly-active user re-login rather than stranding a session.
// Tradeoff: a device idle longer than this is logged out on its next jwt
// refresh; raise the constant to be gentler. NOTE: the first reaper run after a
// decrease deactivates the entire newly-eligible band, in bounded batches
// (MarkTopLevelBatchCount; a large one-time pass).
const TopLevelClientIdleExpiration = 30 * 24 * time.Hour

// One batch of closed connections older than $1, at most $2, with their
// location, latency and speed rows. The candidates are read through
// network_client_connection_closed_disconnect_time, which holds closed
// connections only.
const removeDisconnectedConnectionsSql = `
	WITH candidate AS (
		SELECT connection_id
		FROM network_client_connection
		WHERE
			connected = false AND
			disconnect_time < $1
		LIMIT $2
	), deleted_location AS (
		DELETE FROM network_client_location
		USING candidate
		WHERE network_client_location.connection_id = candidate.connection_id
	), deleted_latency AS (
		DELETE FROM network_client_latency
		USING candidate
		WHERE network_client_latency.connection_id = candidate.connection_id
	), deleted_speed AS (
		DELETE FROM network_client_speed
		USING candidate
		WHERE network_client_speed.connection_id = candidate.connection_id
	)
	DELETE FROM network_client_connection
	USING candidate
	WHERE network_client_connection.connection_id = candidate.connection_id
`

// Tunables of RemoveDisconnectedNetworkClients's passes. Each is a batch
// bound, so that no single transaction holds its locks for long. A pass whose
// count is not positive is skipped.
type RemoveDisconnectedNetworkClientsSettings struct {
	// The most closed connections one statement deletes, with their location,
	// latency and speed rows: 50,000, since that cascade is a set of primary
	// key probes.
	ConnectionBatchCount int
	// The most idle top-level clients one transaction marks inactive: 10,000,
	// each with its revocation records and removal effects in the same
	// transaction.
	MarkTopLevelBatchCount int
	// The most inactive clients one statement hard deletes: 10,000.
	ReapInactiveBatchCount int
	// The most child clients one statement bumps out of the reap band, and the
	// most one statement reaps: 10,000, as both passes walk the same stale
	// auth_time band.
	ReapChildBatchCount int
}

func DefaultRemoveDisconnectedNetworkClientsSettings() *RemoveDisconnectedNetworkClientsSettings {
	return &RemoveDisconnectedNetworkClientsSettings{
		ConnectionBatchCount:   50000,
		MarkTopLevelBatchCount: 10000,
		ReapInactiveBatchCount: 10000,
		ReapChildBatchCount:    10000,
	}
}

// `minConnectionTime` bounds how long disconnected connection rows are
// retained. `minClientTime` bounds when disconnected clients are reaped —
// a client is reaped only if it has not authed or connected since
// `minClientTime` (see the auth_time refresh in `ConnectNetworkClient`).
// Keep the client window much larger than the connection window: provisioned
// child clients (e.g. proxy devices, see `proxy_device_config`) cannot
// recover from a reaped client_id. `minTopLevelAuthTime` bounds the idle
// top-level marker (TopLevelClientIdleExpiration), which leaves the clients of
// sidecar.yml's urnetwork_edge alone (owner decision 591), and marks nothing
// while the process has only a failed first read of the file (QD-1079). Under
// the default settings.
func RemoveDisconnectedNetworkClients(ctx context.Context, minConnectionTime time.Time, minClientTime time.Time, minTopLevelAuthTime time.Time) {
	RemoveDisconnectedNetworkClientsWithSettings(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime, DefaultRemoveDisconnectedNetworkClientsSettings())
}

// RemoveDisconnectedNetworkClients under the caller's batch bounds.
func RemoveDisconnectedNetworkClientsWithSettings(
	ctx context.Context,
	minConnectionTime time.Time,
	minClientTime time.Time,
	minTopLevelAuthTime time.Time,
	settings *RemoveDisconnectedNetworkClientsSettings,
) {
	// remove old disconnected connections in bounded batches, cascading
	// network_client_location/latency/speed for the same connection ids in one
	// statement. The per-connection tables are keyed by connection_id, so the
	// cascade is a set of pk probes instead of the full-table anti-joins this
	// used to do (see SweepOrphanNetworkClientData for the safety net).
	// keep batches bounded so no single tx holds locks for long
	for 0 < settings.ConnectionBatchCount {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				removeDisconnectedConnectionsSql,
				minConnectionTime.UTC(),
				settings.ConnectionBatchCount,
			))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		if batchCount < int64(settings.ConnectionBatchCount) {
			break
		}
	}

	// mark abandoned top-level clients inactive in bounded batches: no auth or
	// connect since `minTopLevelAuthTime` (auth_time refreshes on both) and no
	// live connection. Marking makes the jwt refresh fail so the app logs the
	// user out; the reap below hard deletes the row
	// `NetworkClientReapAfterDeactivate` after deactivate_time. A paid guest's
	// device is left, since nothing else opens its network (paid_guest_model.go).
	// Its auth_time stays its last use, which a restore of the plan reads
	// (unreachable_guest_model.go), so every run finds these few devices again. The
	// batches after the one that kept them pass over them.
	//
	// The clients of sidecar.yml's urnetwork_edge are never marked (owner
	// decision 591; §13.6, §19.4): an edge block's platform clients connect
	// only while a process holds their deploy slot, so a slot no process has
	// held for TopLevelClientIdleExpiration would otherwise lose its clients,
	// and api's mint (MintEdgeClient), which answers only a client it finds
	// active, would refuse the next deploy into it. The set is bounded by
	// edge.yml (SlotCount times K a block and host), so each batch steps over
	// at most that many rows. An operator's removal still ends one: it is
	// inactive, and the inactive reap below takes it like any other. With no
	// urnetwork_edge in sidecar.yml, $3 is null and no network is left out.
	//
	// A run whose read is a failed first read marks nothing (QD-1079): the
	// file is there but the process has never read it, so that read names no
	// urnetwork_edge whatever the file does, and marking would retire the edge's
	// idle slots, which the mint then refuses until the hard reap. Ordinary idle
	// clients wait for the first good read, minutes against the 30-day
	// threshold. An absent file is no failed read and lets the pass run. The
	// other passes run either way.
	sidecarConfig := server.CurrentSidecarConfig()
	var edgeNetworkId *server.Id
	if networkId, ok := sidecarConfig.UrnetworkEdge(); ok {
		edgeNetworkId = &networkId
	}
	markTopLevel := !sidecarConfig.FailedFirstRead()
	if !markTopLevel {
		glog.Warningf("[ncm]sidecar.yml is there but has not been read, so no idle top level client is marked this run\n")
	}
	paidGuestClientIds := []server.Id{}
	for markTopLevel && 0 < settings.MarkTopLevelBatchCount {
		candidateCount := 0
		var batchCount int64
		keptClientIds := []server.Id{}
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// an attempt that does not commit marked nothing
			candidateCount = 0
			batchCount = 0
			keptClientIds = keptClientIds[:0]
			clientIds := []server.Id{}
			clientNetworkIds := map[server.Id]server.Id{}
			result, err := tx.Query(
				ctx,
				`
					WITH candidate AS MATERIALIZED (
						SELECT network_client.client_id
						FROM network_client
						LEFT JOIN network_client_connection ON
							network_client_connection.client_id = network_client.client_id AND
							network_client_connection.connected = true
						WHERE
							network_client.active = true AND
							network_client.source_client_id IS NULL AND
							network_client.auth_time < $1 AND
							network_client.network_id IS DISTINCT FROM $3 AND
							network_client_connection.client_id IS NULL AND
							NOT (network_client.client_id = ANY($4))
						ORDER BY network_client.auth_time ASC, network_client.client_id ASC
						LIMIT $2
					)
					SELECT network_client.client_id, network_client.network_id
					FROM network_client
					JOIN candidate ON candidate.client_id = network_client.client_id
					LEFT JOIN network_client_connection ON
						network_client_connection.client_id = network_client.client_id AND
						network_client_connection.connected = true
					WHERE
						network_client.active = true AND
						network_client.source_client_id IS NULL AND
						network_client.auth_time < $1 AND
						network_client.network_id IS DISTINCT FROM $3 AND
						network_client_connection.client_id IS NULL
					ORDER BY network_client.client_id
					FOR UPDATE OF network_client
				`,
				minTopLevelAuthTime.UTC(),
				settings.MarkTopLevelBatchCount,
				edgeNetworkId,
				paidGuestClientIds,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId, networkId server.Id
					server.Raise(result.Scan(&clientId, &networkId))
					clientIds = append(clientIds, clientId)
					clientNetworkIds[clientId] = networkId
				}
			})
			candidateCount = len(clientIds)
			paidGuests := paidGuestNetworkIdsInTx(ctx, tx, slices.Collect(maps.Values(clientNetworkIds)), server.NowUtc())
			clientIds = slices.DeleteFunc(clientIds, func(clientId server.Id) bool {
				if !paidGuests[clientNetworkIds[clientId]] {
					return false
				}
				keptClientIds = append(keptClientIds, clientId)
				delete(clientNetworkIds, clientId)
				return true
			})
			if len(clientIds) == 0 {
				return
			}
			// as every deactivation (deactivateLockedNetworkClientsInTx): the
			// revocation records refuse the clients before the marking commits
			server.Raise(session.RevokeNetworkClientRecordsInTx(ctx, tx, clientNetworkIds))

			// The ordered FOR UPDATE above completes before the UPDATE reads the
			// primary database clock, so a lifecycle reader that won the row lock
			// remains earlier than the deactivation it delayed even across hosts.
			markedSessionIds := map[server.Id][]server.Id{}
			marked, err := tx.Query(
				ctx,
				`
					WITH lifecycle_clock AS MATERIALIZED (
						SELECT clock_timestamp() AT TIME ZONE 'UTC' AS deactivate_time
					)
					UPDATE network_client
					SET
						active = false,
						deactivate_time = lifecycle_clock.deactivate_time
					FROM lifecycle_clock
					WHERE
						network_client.client_id = ANY($1) AND
						network_client.active = true
					RETURNING network_client.network_id, network_client.session_id
				`,
				clientIds,
			)
			server.WithPgResult(marked, err, func() {
				for marked.Next() {
					var networkId server.Id
					var sessionId *server.Id
					server.Raise(marked.Scan(&networkId, &sessionId))
					batchCount += 1
					if sessionId != nil {
						markedSessionIds[networkId] = append(markedSessionIds[networkId], *sessionId)
					}
				}
			})
			// as every deactivation (deactivateLockedNetworkClientsInTx)
			server.Raise(removeDeactivatedProvideKeysInTx(ctx, tx, clientIds))
			// and §7.10's removal effects, rev/ objects owed among them
			removal := &Removal{Reason: sidecar.RevocationReasonDeactivated, Time: server.NowUtc()}
			for _, clientId := range clientIds {
				removal.Subjects = append(removal.Subjects, &RemovalSubject{
					NetworkId: clientNetworkIds[clientId],
					Kind:      sidecar.RevocationKindClient,
					SubjectId: clientId,
				})
			}
			server.Raise(ApplyRemovalEffectsInTx(ctx, tx, removal))
			// the 30-day idle reap frees the marked clients' own sessions, as a
			// removal does (session_cap.go)
			server.Raise(queueClientSessionFreeInTx(withSessionFreePath(ctx, session.SessionFreePathIdleReap), tx, markedSessionIds))
		}, server.TxReadCommitted)
		if 0 < batchCount {
			glog.Infof("[ncm]marked %d abandoned top level clients inactive\n", batchCount)
		}
		paidGuestClientIds = append(paidGuestClientIds, keptClientIds...)
		if candidateCount < settings.MarkTopLevelBatchCount {
			break
		}
	}

	// Capture the deleted client_ids so we can sweep their identity keys from
	// redis below, and target the dependent-table cascades (provide_key,
	// proxy_device_config, client_tls_certificate, device) at exactly the
	// reaped ids instead of full-table anti-joins. device_ids are captured for
	// the device cascade, which re-checks that no other client still
	// references the device.
	var reapedClientIds []server.Id
	var reapedDeviceIds []server.Id
	// Keep returned identities local to an attempt. MaintenanceTx may rerun
	// after DELETE RETURNING was read but its transaction did not commit.
	collectReaped := func(rows server.PgResult, err error) (clientIds []server.Id, deviceIds []server.Id) {
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var clientId server.Id
				var deviceId *server.Id
				server.Raise(rows.Scan(&clientId, &deviceId))
				clientIds = append(clientIds, clientId)
				if deviceId != nil {
					deviceIds = append(deviceIds, *deviceId)
				}
			}
		})
		return
	}

	// inactive clients reap `NetworkClientReapAfterDeactivate` after their
	// deactivate_time; rows deactivated before that column existed (NULL)
	// fall back to create_time, which was the previous behavior
	// bounded batches so no single tx holds locks for long, and driven by the
	// network_client_inactive_reap_time partial index (oldest deactivation
	// first) instead of a full scan of the active = false band
	for 0 < settings.ReapInactiveBatchCount {
		var batchClientIds, batchDeviceIds []server.Id
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			batchClientIds, batchDeviceIds = nil, nil
			rows, err := tx.Query(
				ctx,
				`
				DELETE FROM network_client
				WHERE client_id IN (
					SELECT client_id
					FROM network_client
					WHERE COALESCE(network_client.deactivate_time, network_client.create_time) < $1 AND active = false
					ORDER BY COALESCE(network_client.deactivate_time, network_client.create_time) ASC
					LIMIT $2
				)
				RETURNING client_id, device_id
				`,
				minClientTime.UTC(),
				settings.ReapInactiveBatchCount,
			)
			batchClientIds, batchDeviceIds = collectReaped(rows, err)
		}, server.TxReadCommitted)
		// Only the successful attempt owns downstream cleanup.
		reapedClientIds = append(reapedClientIds, batchClientIds...)
		reapedDeviceIds = append(reapedDeviceIds, batchDeviceIds...)
		if len(batchClientIds) < settings.ReapInactiveBatchCount {
			break
		}
	}

	// bump currently-connected children out of the stale-auth_time band before
	// the child reap walks it. auth_time refreshes only on auth and (throttled)
	// connect, so a long-connected child's auth_time falls behind
	// `minClientTime`; the reap can never delete it (it has a connection), so
	// without this pass it sits in the band forever and is LEFT-JOIN probed on
	// every run (every 5 minutes) -- the walk is O(|stale band|) per run. The
	// bump costs one write per connected child per
	// `NetworkClientReapAfterDeactivate` instead of a probe every run.
	// termination: bumped rows leave the band (auth_time = now >= $1), so each
	// batch shrinks it and the loop drains.
	// driver = the network_client_child_reap_auth_time partial index; probe =
	// network_client_connection_connected_client_id (connected, client_id).
	// ReapChildBatchCount bounds this pass and the child reap below alike.
	for 0 < settings.ReapChildBatchCount {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
				WITH batch AS (
					SELECT network_client.client_id
					FROM network_client
					WHERE
						network_client.source_client_id IS NOT NULL AND
						network_client.auth_time < $1 AND
						EXISTS (
							SELECT 1 FROM network_client_connection
							WHERE network_client_connection.client_id = network_client.client_id AND
								network_client_connection.connected
						)
					LIMIT $2
				)
				UPDATE network_client
				SET auth_time = $3
				FROM batch
				WHERE network_client.client_id = batch.client_id
				`,
				minClientTime.UTC(),
				settings.ReapChildBatchCount,
				server.NowUtc(),
			))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		if 0 < batchCount {
			glog.Infof("[ncm]bumped %d connected child clients out of the reap band\n", batchCount)
		}
		if batchCount < int64(settings.ReapChildBatchCount) {
			break
		}
	}

	// remove network clients with a parent, not seen since `minClientTime`,
	// and without a connection. auth_time (not create_time) is the reap key:
	// it is refreshed on every auth, on (throttled) connect, and by the bump
	// above while connected, so a client in regular use is never reaped no
	// matter how old it is.
	// important: to delete clients without a source id (top level clients),
	//            the app will need to create a new client id for these clients when it notices the existing jwt fails
	// bounded batches (see the inactive reap above); driven by the
	// network_client_child_reap_auth_time partial index, oldest auth_time first
	for 0 < settings.ReapChildBatchCount {
		var batchClientIds, batchDeviceIds []server.Id
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			batchClientIds, batchDeviceIds = nil, nil
			rows, err := tx.Query(
				ctx,
				`
				DELETE FROM network_client
				USING (
					SELECT network_client.client_id
					FROM network_client
						LEFT JOIN network_client_connection ON network_client_connection.client_id = network_client.client_id
					WHERE
						network_client.auth_time < $1
						AND network_client.source_client_id IS NOT NULL
						AND network_client_connection.client_id IS NULL
					ORDER BY network_client.auth_time ASC
					LIMIT $2
				) t
				WHERE network_client.client_id = t.client_id
				RETURNING network_client.client_id, network_client.device_id, network_client.network_id, network_client.source_client_id, network_client.session_id
				`,
				minClientTime.UTC(),
				settings.ReapChildBatchCount,
			)
			// this reap removes active children too, so the revocation
			// records refuse every removed row before the batch commits
			retired := []session.RetiredClient{}
			deletedSessionIds := map[server.Id][]server.Id{}
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId, networkId server.Id
					var deviceId, sourceClientId, sessionId *server.Id
					server.Raise(rows.Scan(&clientId, &deviceId, &networkId, &sourceClientId, &sessionId))
					batchClientIds = append(batchClientIds, clientId)
					if deviceId != nil {
						batchDeviceIds = append(batchDeviceIds, *deviceId)
					}
					retired = append(retired, session.RetiredClient{ClientId: clientId, NetworkId: networkId, SourceClientId: sourceClientId})
					if sessionId != nil {
						deletedSessionIds[networkId] = append(deletedSessionIds[networkId], *sessionId)
					}
				}
			})
			server.Raise(session.RevokeRetiredClientRecordsInTx(ctx, tx, retired))
			// and tombstones their push-token rows in the same write (§18.7's step
			// 0): this reap deletes active children without §7.10's chain, and a
			// child, a sidecar's client among them, may hold a token. A no-op
			// without MG8.
			_, tombstoneErr := TombstonePushTokenInTx(ctx, tx, batchClientIds)
			server.Raise(tombstoneErr)
			// a child that owned its session (a hosted proxy a client token
			// created) frees it; a child carrying its parent's session frees
			// nothing while the parent is active (session_cap.go)
			server.Raise(queueClientSessionFreeInTx(withSessionFreePath(ctx, session.SessionFreePathStaleChild), tx, deletedSessionIds))
		}, server.TxReadCommitted)
		reapedClientIds = append(reapedClientIds, batchClientIds...)
		reapedDeviceIds = append(reapedDeviceIds, batchDeviceIds...)
		if len(batchClientIds) < settings.ReapChildBatchCount {
			break
		}
	}

	removeReapedNetworkClientDependents(ctx, reapedClientIds, reapedDeviceIds)
}

// Removes the dependents of hard deleted clients after their delete commits:
// per-client Redis state, then the tables keyed by the reaped ids, as
// targeted deletes chunked to bound statement size. A device goes only once no
// other client references it (a child shares its parent's device).
func removeReapedNetworkClientDependents(ctx context.Context, reapedClientIds []server.Id, reapedDeviceIds []server.Id) {
	// Sweep per-client redis state outside the DB transaction. Plain pipelines
	// auto-route these unrelated client hash slots, while bounded chunks avoid
	// the old several-serialized-round-trips-per-id tail (which stretched a
	// large production reap beyond 95 minutes after all PG bands were empty).
	removeReapedClientRedisState(ctx, reapedClientIds)

	// (cascade) the dependent tables are all keyed by the reaped ids, so the
	// cascades below are targeted deletes on those ids (chunked to bound
	// statement size) instead of full-table anti-joins over provide_key,
	// proxy_device_config, client_tls_certificate, and device. Orphans created
	// by any other path are caught by the low-cadence
	// SweepOrphanNetworkClientData safety net.
	removedProxyIds := removeProxyDeviceConfigsForClientIds(ctx, reapedClientIds)
	removeProxyClientData(ctx, removedProxyIds)
	removeProvideKeysForClientIds(ctx, reapedClientIds)

	for chunk := range slices.Chunk(reapedClientIds, removeCascadeChunkCount) {
		var locationReliabilityCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// (cascade) remove TLS certificates of the reaped clients
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM client_tls_certificate
				WHERE client_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
			// (cascade) and their provider install category
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM network_client_provider_intent
				WHERE client_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
			// (cascade) and their monthly usage, which is kept only while a
			// client can still read it (ClientDataUsageRetainedMonths)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM network_client_data_usage
				WHERE client_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
			// (cascade) and their roles, which a reaped client's identity
			// lookup would otherwise still return
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM network_client_role
				WHERE client_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
			// (cascade) and their owner rows, which go with their client (§7.7)
			if server.SidecarMg0Linked() {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					DELETE FROM network_client_owner
					WHERE client_id = ANY($1::uuid[])
					`,
					idStrings(chunk),
				))
			}
			// (cascade) and their location folds, which outlived them by up to
			// 31 days (network_client_location_reliability_retention.go). No
			// reader needs one past its client, and the pass cannot write it
			// again: both its reads join network_client.
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM network_client_location_reliability
				WHERE client_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
			locationReliabilityCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		// counted once the chunk committed
		countRetentionDeletedRows(RetentionTableNetworkClientLocationReliability, locationReliabilityCount)
	}

	for chunk := range slices.Chunk(reapedDeviceIds, removeCascadeChunkCount) {
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// (cascade) remove the reaped clients' devices that no other
			// client still references
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM device
				WHERE
					device_id = ANY($1::uuid[]) AND
					NOT EXISTS (
						SELECT 1 FROM network_client
						WHERE network_client.device_id = device.device_id
					)
				`,
				idStrings(chunk),
			))
		}, server.TxReadCommitted)
	}
}

// removeCascadeChunkCount bounds the id-array size of a single targeted
// cascade delete statement.
const removeCascadeChunkCount = 10000

// Redis cleanup keys span arbitrary cluster slots. Keep each plain pipeline
// bounded while amortizing one Redis health check / network round trip over a
// meaningful cohort. Every queued operation below is idempotent, so the
// cluster client's documented pipeline retry behavior is safe.
const removeRedisCleanupChunkCount = 1000

func forEachReapedClientRedisChunk(clientIds []server.Id, cleanup func([]server.Id)) {
	for chunk := range slices.Chunk(clientIds, removeRedisCleanupChunkCount) {
		cleanup(chunk)
	}
}

func removeReapedClientRedisState(ctx context.Context, clientIds []server.Id) {
	forEachReapedClientRedisChunk(clientIds, func(chunk []server.Id) {
		server.Redis(ctx, func(r server.RedisClient) {
			// both reverse index versions (verifyClientEgressKeys), per client
			reverseCmds := make([][]*redis.MapStringStringCmd, len(chunk))
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range chunk {
					pipe.Del(ctx, clientPublicKeyRedisKey(clientId))
					pipe.Del(ctx, clientPostQuantumKeyRedisKey(clientId))
					// the whole provide mirror, whatever its keys were: they are
					// deleted at deactivation, and that post can be lost. One
					// client's keys share a slot
					pipe.Del(ctx, provideMirrorInvalidationKeys(clientId)...)
					for _, reverseKey := range verifyClientEgressKeys(clientId) {
						reverseCmds[i] = append(reverseCmds[i], pipe.HGetAll(ctx, reverseKey))
					}
				}
				return nil
			})
			server.Raise(err)

			forwardEntryCount := 0
			_, err = r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range chunk {
					for version, reverseKey := range verifyClientEgressKeys(clientId) {
						entries, err := reverseCmds[i][version].Result()
						server.Raise(err)
						for field := range entries {
							parsed := parseVerifyClientEgressField(field)
							// Atomic compare-delete: a recycled address may already
							// belong to another client, which must not be clobbered.
							for _, egressHashHex := range parsed.forwardHashes() {
								removeVerifyEgressAddressForClient(ctx, pipe, clientId, egressHashHex)
								forwardEntryCount++
							}
							pipe.Del(ctx, verifyClientEgressLeaseKey(reverseKey, parsed.address))
						}
					}
				}
				return nil
			})
			if 0 < forwardEntryCount {
				server.Raise(err)
			}

			// Only discard the reverse evidence after every conditional forward
			// delete has succeeded. Cross-slot pipeline execution is not globally
			// ordered; separating the waves keeps a partial cluster failure
			// retryable instead of orphaning an undeleted forward entry.
			eligibleMembers := make([]any, len(chunk))
			_, err = r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range chunk {
					// one key per DEL: the versions hash to different slots
					for _, reverseKey := range verifyClientEgressKeys(clientId) {
						pipe.Del(ctx, reverseKey)
					}
					eligibleMembers[i] = clientId.String()
				}
				pipe.SRem(ctx, verifyEligibleKey, eligibleMembers...)
				return nil
			})
			server.Raise(err)
		})
	})
}

type releasedProxyEgress struct {
	ClientID server.Id
	IPv4     *int64
}

func clearReleasedProxyEgress(ctx context.Context, released []releasedProxyEgress) {
	cleared := map[server.Id]bool{}
	for _, item := range released {
		if item.IPv4 != nil && !cleared[item.ClientID] {
			// The HMAC key is deliberately unavailable in the model cleanup
			// layer. The reverse index is authoritative and lets release remove
			// every keyed entry for this client without guessing a namespace.
			// Direct transports own independent leases and survive allocation release.
			clearVerifyProxyEgressForClient(ctx, item.ClientID)
			cleared[item.ClientID] = true
		}
	}
}

// removeProxyDeviceConfigsForClientIds deletes the proxy device configs of the
// given clients and their redis mirrors (removeProxyDeviceConfigMirrors),
// returning the removed proxy ids.
func removeProxyDeviceConfigsForClientIds(ctx context.Context, clientIds []server.Id) []server.Id {
	removedProxyIds := []server.Id{}
	for chunk := range slices.Chunk(clientIds, removeCascadeChunkCount) {
		var chunkProxyIds []server.Id
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// reset in case the tx is retried on a transient error
			chunkProxyIds = nil

			result, err := tx.Query(
				ctx,
				`
				DELETE FROM proxy_device_config
				WHERE client_id = ANY($1::uuid[])
				RETURNING proxy_id
				`,
				idStrings(chunk),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var proxyId server.Id
					server.Raise(result.Scan(&proxyId))
					chunkProxyIds = append(chunkProxyIds, proxyId)
				}
			})
		}, server.TxReadCommitted)
		removedProxyIds = append(removedProxyIds, chunkProxyIds...)
	}

	removeProxyDeviceConfigMirrors(ctx, removedProxyIds)

	return removedProxyIds
}

// removeProxyClientData deletes proxy_client and proxy_client_change rows for
// the removed proxy ids.
// proxy_client rows are otherwise never deleted, and each wg proxy instance
// restores all rows for its (host, block) as wg clients at startup and reads
// them all again on every reconcile, whether or not the proxy is still active
// - so stale rows must be reaped. A deactivated proxy's rows go with its
// client two days after the deactivation (RemoveRetiredHostedProxyClients).
// change rows are reaped so the startup full sync (GetProxyClientsSince from 0)
// stays bounded.
func removeProxyClientData(ctx context.Context, proxyIds []server.Id) {
	for chunk := range slices.Chunk(proxyIds, removeCascadeChunkCount) {
		var released []releasedProxyEgress
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			released = nil
			result, err := tx.Query(
				ctx,
				`
				DELETE FROM proxy_client
				WHERE proxy_id = ANY($1::uuid[])
				RETURNING client_id, client_ipv4
				`,
				idStrings(chunk),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var item releasedProxyEgress
					server.Raise(result.Scan(&item.ClientID, &item.IPv4))
					released = append(released, item)
				}
			})
		}, server.TxReadCommitted)
		clearReleasedProxyEgress(ctx, released)

		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM proxy_client_change
				WHERE proxy_id = ANY($1::uuid[])
				`,
				idStrings(chunk),
			))
		}, server.TxReadCommitted)
	}
}

// removeProvideKeysForClientIds deletes the provide keys of the given clients
// and their redis mirrors (provide modes and per-mode secret keys).
func removeProvideKeysForClientIds(ctx context.Context, clientIds []server.Id) {
	for chunk := range slices.Chunk(clientIds, removeRedisCleanupChunkCount) {
		clientProvideModes := map[server.Id][]ProvideMode{}
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// reset in case the tx is retried on a transient error
			clientProvideModes = map[server.Id][]ProvideMode{}

			result, err := tx.Query(
				ctx,
				`
				DELETE FROM provide_key
				WHERE client_id = ANY($1::uuid[])
				RETURNING client_id, provide_mode
				`,
				idStrings(chunk),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var provideMode ProvideMode
					server.Raise(result.Scan(&clientId, &provideMode))
					clientProvideModes[clientId] = append(clientProvideModes[clientId], provideMode)
				}
			})
		}, server.TxReadCommitted)

		server.Redis(ctx, func(r server.RedisClient) {
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for clientId, provideModes := range clientProvideModes {
					pipe.Del(ctx, provideMirrorInvalidationKeys(clientId)...)
					for _, provideMode := range provideModes {
						pipe.Del(ctx, provideModeSecretKeyKey(clientId, provideMode))
					}
				}
				return nil
			})
			server.Raise(err)
		})
	}
}

// SweepOrphanNetworkClientData pages every network-client dependent table to
// completion in one call: the on-demand `bringyourctl db sweep-orphans` path.
func SweepOrphanNetworkClientData(ctx context.Context, sliceSize int) (removedCount int64) {
	removedCount, _, _ = SweepOrphanNetworkClientDataFrom(ctx, SweepOrphanCursor{}, 0, sliceSize)
	return
}

// SweepOrphanNetworkClientDataFrom removes rows in the network-client dependent
// tables whose parent row no longer exists. RemoveDisconnectedNetworkClients
// cascades dependents together with the parent deletes, and a closed
// connection's location, latency and speed rows go in the 30 s closed-connection
// sweep (SweepClosedConnectionDependents), so this is a low-cadence safety net
// for orphans left by other deletion paths or older releases, not the primary
// cleanup mechanism. Each table is paged in
// primary-key order, with at most sliceSize selected keys per page (see
// sweepOrphanCursor).
//
// A call pages at most maxRowCount rows starting from start, and returns the
// position it stopped at. Pass the returned cursor as the next call's start to
// resume; done reports that every table has been fully paged, so the caller can
// begin a fresh pass. maxRowCount <= 0 pages every table to completion.
func SweepOrphanNetworkClientDataFrom(
	ctx context.Context,
	start SweepOrphanCursor,
	maxRowCount int,
	sliceSize int,
) (removedCount int64, end SweepOrphanCursor, done bool) {
	return sweepOrphanSteps(
		ctx,
		sweepOrphanNetworkClientSteps(),
		start,
		maxRowCount,
		sliceSize,
	)
}

// Step order is the persisted cursor's table identity; keep existing positions
// stable. Steps that clear mirrors after each committed page supply sweep.
func sweepOrphanNetworkClientSteps() []sweepOrphanStep {
	steps := []sweepOrphanStep{
		// per-connection tables whose connection is gone, keyed by connection_id
		{
			table: "network_client_location",
			sql: `
		WITH slice AS (
			SELECT connection_id
			FROM network_client_location
			WHERE ($1 OR connection_id > $2)
			ORDER BY connection_id
			LIMIT $3
		), del AS (
			DELETE FROM network_client_location
			USING slice
			WHERE
				network_client_location.connection_id = slice.connection_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client_connection
					WHERE network_client_connection.connection_id = network_client_location.connection_id
				)
			RETURNING 1
		), bound AS (
			SELECT connection_id FROM slice ORDER BY connection_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.connection_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		},
		{
			table: "network_client_latency",
			sql: `
		WITH slice AS (
			SELECT connection_id
			FROM network_client_latency
			WHERE ($1 OR connection_id > $2)
			ORDER BY connection_id
			LIMIT $3
		), del AS (
			DELETE FROM network_client_latency
			USING slice
			WHERE
				network_client_latency.connection_id = slice.connection_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client_connection
					WHERE network_client_connection.connection_id = network_client_latency.connection_id
				)
			RETURNING 1
		), bound AS (
			SELECT connection_id FROM slice ORDER BY connection_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.connection_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		},
		{
			table: "network_client_speed",
			sql: `
		WITH slice AS (
			SELECT connection_id
			FROM network_client_speed
			WHERE ($1 OR connection_id > $2)
			ORDER BY connection_id
			LIMIT $3
		), del AS (
			DELETE FROM network_client_speed
			USING slice
			WHERE
				network_client_speed.connection_id = slice.connection_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client_connection
					WHERE network_client_connection.connection_id = network_client_speed.connection_id
				)
			RETURNING 1
		), bound AS (
			SELECT connection_id FROM slice ORDER BY connection_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.connection_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		},
		{
			table:            "proxy_device_config",
			newCursorTargets: func() []any { return []any{new(server.Id)} },
			sweep:            sweepOrphanProxyDeviceConfigs,
		},
		{
			table:            "proxy_client",
			newCursorTargets: func() []any { return []any{new(server.Id)} },
			sweep:            sweepOrphanProxyClients,
		},
		// change rows whose proxy client is gone, keyed by (proxy_host, block, change_id)
		{
			table: "proxy_client_change",
			sql: `
		WITH slice AS (
			SELECT proxy_host, block, change_id
			FROM proxy_client_change
			WHERE ($1 OR (proxy_host, block, change_id) > ($2, $3, $4))
			ORDER BY proxy_host, block, change_id
			LIMIT $5
		), del AS (
			DELETE FROM proxy_client_change
			USING slice
			WHERE
				proxy_client_change.proxy_host = slice.proxy_host AND
				proxy_client_change.block = slice.block AND
				proxy_client_change.change_id = slice.change_id AND
				NOT EXISTS (
					SELECT 1 FROM proxy_client
					WHERE proxy_client.proxy_id = proxy_client_change.proxy_id
				)
			RETURNING 1
		), bound AS (
			SELECT proxy_host, block, change_id
			FROM slice
			ORDER BY proxy_host DESC, block DESC, change_id DESC
			LIMIT 1
		)
		SELECT
			(SELECT count(*) FROM slice),
			(SELECT count(*) FROM del),
			bound.proxy_host, bound.block, bound.change_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(string), new(string), new(int64)} },
		},
		// provide keys use a bounded full-key page and locked-tuple deletion
		{
			table:            "provide_key",
			newCursorTargets: func() []any { return []any{new(server.Id), new(ProvideMode)} },
			sweep:            sweepOrphanProvideKeyCursor,
		},
		// TLS certificates whose client is gone, keyed by client_id
		{
			table: "client_tls_certificate",
			sql: `
		WITH slice AS (
			SELECT client_id
			FROM client_tls_certificate
			WHERE ($1 OR client_id > $2)
			ORDER BY client_id
			LIMIT $3
		), del AS (
			DELETE FROM client_tls_certificate
			USING slice
			WHERE
				client_tls_certificate.client_id = slice.client_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client
					WHERE network_client.client_id = client_tls_certificate.client_id
				)
			RETURNING 1
		), bound AS (
			SELECT client_id FROM slice ORDER BY client_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.client_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		},
		// devices no client references, keyed by device_id
		{
			table: "device",
			sql: `
		WITH slice AS (
			SELECT device_id
			FROM device
			WHERE ($1 OR device_id > $2)
			ORDER BY device_id
			LIMIT $3
		), del AS (
			DELETE FROM device
			USING slice
			WHERE
				device.device_id = slice.device_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client
					WHERE network_client.device_id = device.device_id
				)
			RETURNING 1
		), bound AS (
			SELECT device_id FROM slice ORDER BY device_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.device_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		},
	}
	if server.SidecarMg0Linked() {
		// owner rows whose client is gone, keyed by client_id. A row outlives its
		// client only when the reap's cascade was interrupted.
		steps = append(steps, sweepOrphanStep{
			table: "network_client_owner",
			sql: `
		WITH slice AS (
			SELECT client_id
			FROM network_client_owner
			WHERE ($1 OR client_id > $2)
			ORDER BY client_id
			LIMIT $3
		), del AS (
			DELETE FROM network_client_owner
			USING slice
			WHERE
				network_client_owner.client_id = slice.client_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client
					WHERE network_client.client_id = network_client_owner.client_id
				)
			RETURNING 1
		), bound AS (
			SELECT client_id FROM slice ORDER BY client_id DESC LIMIT 1
		)
		SELECT (SELECT count(*) FROM slice), (SELECT count(*) FROM del), bound.client_id
		FROM bound
		`,
			newCursorTargets: func() []any { return []any{new(server.Id)} },
		})
	}
	return steps
}

// Proxy device configs whose client is gone, paged by proxy_id. RETURNING
// feeds the redis mirror cleanup and the proxy_client/proxy_client_change
// cascade, so this is its own cursor loop rather than a SQL step: the slice
// statement UNIONs a single bound sentinel row (is_bound = true, slice count,
// max proxy_id) with the deleted proxy_ids (is_bound = false), so pagination
// advances even in slices where nothing was deleted. It keeps
// sweepOrphanCursor's start, budget and resume contract.
func sweepOrphanProxyDeviceConfigs(ctx context.Context, startKey []any, maxRowCount int, sliceSize int) (removedCount int64, rowCount int, endKey []any, done bool) {
	var cursor server.Id
	firstSlice := startKey == nil
	if !firstSlice {
		cursor = startKey[0].(server.Id)
	}
	for {
		var orphanProxyIds []server.Id
		var sliceCount int64
		var maxProxyId server.Id
		gotBound := false
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// reset in case the tx is retried on a transient error
			orphanProxyIds = nil
			sliceCount = 0
			gotBound = false

			result, err := tx.Query(
				ctx,
				`
				WITH slice AS (
					SELECT proxy_id
					FROM proxy_device_config
					WHERE ($1 OR proxy_id > $2)
					ORDER BY proxy_id
					LIMIT $3
				), del AS (
					DELETE FROM proxy_device_config
					USING slice
					WHERE
						proxy_device_config.proxy_id = slice.proxy_id AND
						NOT EXISTS (
							SELECT 1 FROM network_client
							WHERE network_client.client_id = proxy_device_config.client_id
						)
					RETURNING proxy_device_config.proxy_id
				), bound AS (
					SELECT proxy_id FROM slice ORDER BY proxy_id DESC LIMIT 1
				)
				SELECT true, (SELECT count(*) FROM slice), bound.proxy_id
				FROM bound
				UNION ALL
				SELECT false, NULL, del.proxy_id
				FROM del
				`,
				firstSlice,
				cursor,
				sliceSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var isBound bool
					var sc *int64
					var proxyId server.Id
					server.Raise(result.Scan(&isBound, &sc, &proxyId))
					if isBound {
						gotBound = true
						if sc != nil {
							sliceCount = *sc
						}
						maxProxyId = proxyId
					} else {
						orphanProxyIds = append(orphanProxyIds, proxyId)
					}
				}
			})
		}, server.TxReadCommitted)

		removeProxyDeviceConfigMirrors(ctx, orphanProxyIds)
		removeProxyClientData(ctx, orphanProxyIds)

		removedCount += int64(len(orphanProxyIds))
		rowCount += int(sliceCount)
		if !gotBound || sliceCount < int64(sliceSize) {
			return removedCount, rowCount, nil, true
		}
		cursor = maxProxyId
		firstSlice = false
		if 0 < maxRowCount && maxRowCount <= rowCount {
			return removedCount, rowCount, []any{cursor}, false
		}
	}
}

// Proxy clients whose config is gone (including historical/manual deletion
// paths), keyed by proxy_id. This custom cursor mirrors the normal deletion path
// and returns the released egress identity before the row is gone; a generic
// count-only orphan sweep would leave it until TTL. It keeps sweepOrphanCursor's
// start, budget and resume contract.
func sweepOrphanProxyClients(ctx context.Context, startKey []any, maxRowCount int, sliceSize int) (removedCount int64, rowCount int, endKey []any, done bool) {
	var cursor server.Id
	firstSlice := startKey == nil
	if !firstSlice {
		cursor = startKey[0].(server.Id)
	}
	for {
		var released []releasedProxyEgress
		var sliceCount, deletedCount int64
		var maxProxyID server.Id
		gotBound := false
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			released = nil
			sliceCount, deletedCount, gotBound = 0, 0, false
			result, err := tx.Query(ctx, `
				WITH slice AS (
					SELECT proxy_id
					FROM proxy_client
					WHERE ($1 OR proxy_id > $2)
					ORDER BY proxy_id
					LIMIT $3
				), del AS (
					DELETE FROM proxy_client
					USING slice
					WHERE proxy_client.proxy_id = slice.proxy_id
						AND NOT EXISTS (
							SELECT 1 FROM proxy_device_config
							WHERE proxy_device_config.proxy_id = proxy_client.proxy_id
						)
					RETURNING proxy_client.proxy_id, proxy_client.client_id, proxy_client.client_ipv4
				), bound AS (
					SELECT proxy_id FROM slice ORDER BY proxy_id DESC LIMIT 1
				)
				SELECT true, (SELECT count(*) FROM slice), NULL::bigint,
					bound.proxy_id, NULL::uuid, NULL::bigint
				FROM bound
				UNION ALL
				SELECT false, NULL, 1, del.proxy_id, del.client_id, del.client_ipv4
				FROM del
			`, firstSlice, cursor, sliceSize)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var isBound bool
					var scanned, deleted *int64
					var proxyID server.Id
					var clientID *server.Id
					var ipv4 *int64
					server.Raise(result.Scan(&isBound, &scanned, &deleted, &proxyID, &clientID, &ipv4))
					if isBound {
						gotBound, maxProxyID = true, proxyID
						if scanned != nil {
							sliceCount = *scanned
						}
					} else if clientID != nil {
						deletedCount++
						released = append(released, releasedProxyEgress{ClientID: *clientID, IPv4: ipv4})
					}
				}
			})
		}, server.TxReadCommitted)
		clearReleasedProxyEgress(ctx, released)
		removedCount += deletedCount
		rowCount += int(sliceCount)
		if !gotBound || sliceCount < int64(sliceSize) {
			return removedCount, rowCount, nil, true
		}
		cursor, firstSlice = maxProxyID, false
		if 0 < maxRowCount && maxRowCount <= rowCount {
			return removedCount, rowCount, []any{cursor}, false
		}
	}
}

func CreateNetworkClientHandler(ctx context.Context) (handlerId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		handlerId = server.NewId()
		host, _ := server.Host()
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client_handler (
					handler_id,
					heartbeat_time,
					handler_host
				)
				VALUES ($1, $2, $3)
			`,
			handlerId,
			server.NowUtc(),
			host,
		))
	})
	return
}

func HeartbeatNetworkClientHandler(ctx context.Context, handlerId server.Id) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_client_handler
				SET
					heartbeat_time = $2
				WHERE
					handler_id = $1
			`,
			handlerId,
			server.NowUtc(),
		))
		if tag.RowsAffected() != 1 {
			returnErr = errors.New("Handler does not exist.")
			return
		}
	})
	return
}

// Whether the handler row exists, read once on the primary without retry. A
// database failure is returned rather than raised, so a caller can count the
// read as one the database did not answer; a programming fault still raises.
func NetworkClientHandlerExists(ctx context.Context, handlerId server.Id) (exists bool, returnErr error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		err, ok := r.(error)
		if _, fault := r.(runtime.Error); fault || !ok {
			panic(r)
		}
		exists, returnErr = false, err
	}()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS(SELECT 1 FROM network_client_handler WHERE handler_id = $1)`,
			handlerId,
		).Scan(&exists))
	}, server.OptReadOnly(), server.OptNoRetry())
	return
}

type NetworkClientConnectionStatus struct {
	Connected    bool
	ClientExists bool
}

func (self *NetworkClientConnectionStatus) Err() error {
	if !self.Connected {
		return fmt.Errorf("force disconnected")
	}
	if !self.ClientExists {
		return fmt.Errorf("client does not exist")
	}
	return nil
}

func GetNetworkClientConnectionStatus(ctx context.Context, connectionId server.Id) *NetworkClientConnectionStatus {
	status := &NetworkClientConnectionStatus{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_client_connection.connected,
					network_client.client_id IS NOT NULL AS client_exists
				FROM network_client_connection
				LEFT JOIN network_client ON
					network_client.client_id = network_client_connection.client_id
				WHERE network_client_connection.connection_id = $1
			`,
			connectionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&status.Connected,
					&status.ClientExists,
				))
			}
		})
	})

	return status
}

type DeviceSetNameArgs struct {
	DeviceId   server.Id `json:"device_id"`
	DeviceName string    `json:"device_name"`
}

type DeviceSetNameResult struct {
	Error *DeviceSetNameError `json:"error,omitempty"`
}

type DeviceSetNameError struct {
	Message string `json:"message"`
}

func DeviceSetName(
	setName *DeviceSetNameArgs,
	clientSession *session.ClientSession,
) (setNameResult *DeviceSetNameResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		// a client token renames only its own client's device (AUTHZ1.md);
		// any other device answers as one that does not exist
		tag := server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE device SET
					device_name = $2
				WHERE
					device_id = $1 AND
					network_id = $3 AND
					(
						$4::uuid IS NULL OR
						device_id IN (
							SELECT device_id
							FROM network_client
							WHERE
								client_id = $4 AND
								network_id = $3
						)
					)
			`,
			setName.DeviceId,
			setName.DeviceName,
			clientSession.ByJwt.NetworkId,
			clientSession.ByJwt.ClientId,
		))
		if tag.RowsAffected() != 1 {
			setNameResult = &DeviceSetNameResult{
				Error: &DeviceSetNameError{
					Message: "Device does not exist.",
				},
			}
			return
		}
		setNameResult = &DeviceSetNameResult{}
	})
	return
}

type DeviceSetProvideArgs struct {
	ClientId    server.Id   `json:"client_id"`
	ProvideMode ProvideMode `json:"provide_mode"`
}

type DeviceSetProvideResult struct {
	ProvideMode ProvideMode            `json:"provide_mode"`
	Error       *DeviceSetProvideError `json:"error,omitempty"`
}

type DeviceSetProvideError struct {
	Message string `json:"message"`
}

func DeviceSetProvide(setProvide *DeviceSetProvideArgs, clientSession *session.ClientSession) (*DeviceSetProvideResult, error) {
	// Remote provide-mode setting is not supported: the provide secret keys are
	// device-held (see SetProvide's secretKeys arg) and a remote API call does
	// not have them. Return a spec-conformant error rather than a 500 until the
	// security model is changed to support server-side provide keys.
	return &DeviceSetProvideResult{
		Error: &DeviceSetProvideError{
			Message: "Remote provide-mode setting is not supported.",
		},
	}, nil
}

func Testing_CreateDevice(
	ctx context.Context,
	networkId server.Id,
	deviceId server.Id,
	clientId server.Id,
	deviceName string,
	deviceSpec string,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		createTime := server.NowUtc()

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO device (
					device_id,
					network_id,
					device_name,
					device_spec,
					create_time
				)
				VALUES ($1, $2, $3, $4, $5)
			`,
			deviceId,
			networkId,
			deviceName,
			deviceSpec,
			createTime,
		))

		// a top-level client, its own subject (D-ACL-3)
		subjectColumn, subjectValue := NetworkClientAclSubjectInsert("$1")
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (
					client_id,
					network_id,
					device_id,
					description,
					create_time,
					auth_time`+subjectColumn+`
				)
				VALUES ($1, $2, $3, $4, $5, $5`+subjectValue+`)
			`,
			clientId,
			networkId,
			deviceId,
			deviceName,
			createTime,
		))
	})
}

// Testing_DeleteProvideMirror removes the redis-mirrored provide state for a
// client, simulating an incomplete migration or lost redis state. The db
// `provide_key` rows are left in place so tests can exercise the db fallback
// in `GetProvideModes`/`GetProvideSecretKey`.
func Testing_DeleteProvideMirror(ctx context.Context, clientId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		// all of a client's keys share the {pm_<clientId>} hash tag (same slot)
		keys := []string{provideModesKey(clientId)}
		for _, provideMode := range []ProvideMode{
			ProvideModeNetwork,
			ProvideModeFriendsAndFamily,
			ProvideModePublic,
			ProvideModeStream,
		} {
			keys = append(keys, provideModeSecretKeyKey(clientId, provideMode))
		}
		r.Del(ctx, keys...)
	})
}

// the client error counters use a per-client hash tag and the network error
// counters a per-network hash tag, so the counters spread across cluster
// slots. A previous format put all four under one shared `{client_error}`
// tag (a single slot/node hot spot); the keys carry a short ttl, so
// old-format keys expired on their own.
func clientErrorCountKey(clientId server.Id) string {
	return fmt.Sprintf("{ce_%s}count", clientId)
}

func clientErrorMessageCountKey(clientId server.Id, errorMessage string) string {
	return fmt.Sprintf("{ce_%s}message_%s", clientId, errorMessage)
}

func networkErrorCountKey(networkId server.Id) string {
	return fmt.Sprintf("{cen_%s}count", networkId)
}

func networkErrorMessageCountKey(networkId server.Id, errorMessage string) string {
	return fmt.Sprintf("{cen_%s}message_%s", networkId, errorMessage)
}

func ClientError(ctx context.Context, networkId server.Id, clientId server.Id, connectionId server.Id, op string, err error) {
	ttl := 5 * time.Minute
	warnThreshold := int64(30)

	// scrub the error message
	errorMessage := server.ScrubIpPort(err.Error())

	networkKey := networkErrorCountKey(networkId)
	clientKey := clientErrorCountKey(clientId)
	networkErrorMessageKey := networkErrorMessageCountKey(networkId, errorMessage)
	clientErrorMessageKey := clientErrorMessageCountKey(clientId, errorMessage)

	server.Redis(ctx, func(r server.RedisClient) {

		var networkCountCmd *redis.IntCmd
		var clientCountCmd *redis.IntCmd
		var networkErrorMessageCountCmd *redis.IntCmd
		var clientErrorMessageCountCmd *redis.IntCmd
		// the client and network counters use different hash tags (different
		// slots), so use a plain pipeline, which auto-routes per slot on
		// cluster; a tx pipeline would be cross-slot
		r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			networkCountCmd = pipe.Incr(ctx, networkKey)
			pipe.Expire(ctx, networkKey, ttl)

			clientCountCmd = pipe.Incr(ctx, clientKey)
			pipe.Expire(ctx, clientKey, ttl)

			networkErrorMessageCountCmd = pipe.Incr(ctx, networkErrorMessageKey)
			pipe.Expire(ctx, networkErrorMessageKey, ttl)

			clientErrorMessageCountCmd = pipe.Incr(ctx, clientErrorMessageKey)
			pipe.Expire(ctx, clientErrorMessageKey, ttl)

			return nil
		})

		networkCount, err := networkCountCmd.Result()
		if err == nil {
			if networkCount%warnThreshold == 0 {
				glog.V(1).Infof("[ncm][%s]network has a significant amount of connection errors (%d)\n", networkId, networkCount)
			}
		}

		clientCount, err := clientCountCmd.Result()
		if err == nil {
			if clientCount%warnThreshold == 0 {
				glog.V(1).Infof("[ncm][%s]client has a significant amount of connection errors (%d)\n", clientId, clientCount)
			}
		}

		networkErrorMessageCount, err := networkErrorMessageCountCmd.Result()
		if err == nil {
			if networkErrorMessageCount%warnThreshold == 0 {
				glog.V(1).Infof("[ncm][%s]network has a significant count of connection error message (%d): %s\n", networkId, networkErrorMessageCount, errorMessage)
			}
		}

		clientErrorMessageCount, err := clientErrorMessageCountCmd.Result()
		if err == nil {
			if clientErrorMessageCount%warnThreshold == 0 {
				glog.V(1).Infof("[ncm][%s]client has a significant count of connection error message (%d): %s\n", clientId, clientErrorMessageCount, errorMessage)
			}
		}

	})
}
