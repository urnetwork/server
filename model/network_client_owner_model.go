package model

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The P0 auth fix, §7.4's stage 1 (D-TEAM-1, I-6): no sidecar or agent
// credential administers the network or mints a login. A client whose tokens
// are in a sidecar's hands is marked in network_client_owner at mint, and a
// child of any client is refused alike. The router asks ClientRefusesAdmin on
// the 27 app admin and 10 own client payout routes (api/route_authz.go).
//
// The owner row belongs to migration group MG0, which is pending until its
// Gn-out. A binary that does not link MG0 reads only network_client, so it still
// sees every child, it marks nothing, and it refuses a request for a mark
// (server.SidecarMg0Linked).

// Settings of the client admin check.
type ClientAdminSettings struct {
	// The clients whose answer a process keeps, 32,768 to match clientAuthTimes'
	// bound. Each answer is immutable, so a full map clears and costs one more
	// read per client, never a wrong answer.
	CachedClientMaxCount int64
}

// The cache's bound.
func DefaultClientAdminSettings() *ClientAdminSettings {
	return &ClientAdminSettings{
		CachedClientMaxCount: 32 * 1024,
	}
}

// What this process has read. Each answer is immutable.
var clientRefusesAdminAnswers = newBoundedClientMap[bool](DefaultClientAdminSettings().CachedClientMaxCount)

var clientAdminLookupErrorCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "auth",
	Name:      "client_admin_lookup_errors_total",
	Help:      "Client admin checks with no answer: a failed read, or a client the token's network does not have. Each refuses, so urnetwork_auth_child_admin_calls_total counts it too",
})

func init() {
	prometheus.MustRegister(clientAdminLookupErrorCounter)
}

// Whether the client's tokens are refused on the admin routes that an ordinary
// network's client tokens still reach. True for a child (source_client_id is
// set), for an admin_refused owner row, and when the answer cannot be read. A
// top-level client with no owner row is a legacy client: the shipped apps call
// these routes with such a token until stage 3.
//
// Neither fact ever changes for a client: source_client_id and the owner row are
// written with the client. So an answer is cached for as long as this process
// can hold it, and only a failed lookup is asked again.
func ClientRefusesAdmin(ctx context.Context, networkId server.Id, clientId server.Id) bool {
	if refuses, ok := clientRefusesAdminAnswers.Load(clientId); ok {
		return refuses
	}
	sql := `
		SELECT network_client.source_client_id IS NOT NULL
		FROM network_client
		WHERE
			network_client.client_id = $1 AND
			network_client.network_id = $2
	`
	if server.SidecarMg0Linked() {
		sql = `
			SELECT
				network_client.source_client_id IS NOT NULL OR
				COALESCE(network_client_owner.admin_refused, false)
			FROM network_client
			LEFT JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				network_client.client_id = $1 AND
				network_client.network_id = $2
		`
	}
	found := false
	refuses := false
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, sql, clientId, networkId)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&refuses))
					found = true
				}
			})
		})
	}); r != nil || !found {
		clientAdminLookupErrorCounter.Inc()
		if glog.V(1) {
			glog.Infof("[auth][%s]client admin check has no answer for client %s\n", networkId, clientId)
		}
		return true
	}
	clientRefusesAdminAnswers.Store(clientId, refuses)
	return refuses
}

// Drops this process's cached answers, for a test that writes a client's rows
// directly after the client was asked about.
func Testing_ForgetClientRefusesAdmin() {
	clientRefusesAdminAnswers.Clear()
}

// A client's marks (§7.4, §7.7), set at mint and never changed. A marked
// client's children inherit every one.
type clientMarks struct {
	// the client's tokens never administer the network
	adminRefused bool
	// the client's tokens are sidecar-held: 7-day expiry, the route allowlist and
	// the ClientKey proof (D-TEAM-14). Only sidecars send it; an app device minted
	// admin_refused, and so its window clients, carry none (owner decision 131).
	strictExp bool
	// the client provides no egress (§20.8): exempt from the concurrent and
	// create caps and unlisted, carried in its tokens so connect needs no query
	declaresNoEgress bool
	// the device client of an sdk whose forwarding role left legacy, which its
	// resident tells team hints (§18.6, owner decision 106)
	aclEnforcing bool
	// a sidecar's forwarding client F, which its app's VPN component holds (§7.4,
	// owner decision 197): strict_exp and admin_refused too, its tokens reach
	// only forwardOnlyRoutes and exchange only for the config's r (§7.8). MG8's
	// column, so only a binary that links MG8 reads or writes it
	forwardOnly bool
}

// Whether there is anything to write in an owner row.
func (self clientMarks) marked() bool {
	return self.adminRefused || self.strictExp || self.declaresNoEgress || self.aclEnforcing || self.forwardOnly
}

// Both sets of marks: what a request asks for and what a parent passes down.
func (self clientMarks) union(other clientMarks) clientMarks {
	return clientMarks{
		adminRefused:     self.adminRefused || other.adminRefused,
		strictExp:        self.strictExp || other.strictExp,
		declaresNoEgress: self.declaresNoEgress || other.declaresNoEgress,
		aclEnforcing:     self.aclEnforcing || other.aclEnforcing,
		forwardOnly:      self.forwardOnly || other.forwardOnly,
	}
}

// What a request asks for. A strict_exp client is always admin_refused, so a
// request for the one alone gets both, and a forward_only client is both.
func requestedClientMarks(authClient *AuthNetworkClientArgs) clientMarks {
	return clientMarks{
		adminRefused:     authClient.AdminRefused || authClient.StrictExp || authClient.ForwardOnly,
		strictExp:        authClient.StrictExp || authClient.ForwardOnly,
		declaresNoEgress: authClient.DeclaresNoEgress,
		aclEnforcing:     authClient.AclEnforcing,
		forwardOnly:      authClient.ForwardOnly,
	}
}

// The client's marks, none for a client of another network or with no owner row.
func readClientMarksInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id) (marks clientMarks) {
	if !server.SidecarMg0Linked() {
		return
	}
	// forward_only is MG8's: a binary without it reads none
	forwardOnlyColumn := "false"
	if server.SidecarMg8Linked() {
		forwardOnlyColumn = "COALESCE(network_client_owner.forward_only, false)"
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT
				network_client_owner.admin_refused,
				network_client_owner.strict_exp,
				network_client_owner.declares_no_egress,
				network_client_owner.acl_enforcing,
				`+forwardOnlyColumn+`
			FROM network_client_owner
			INNER JOIN network_client ON network_client.client_id = network_client_owner.client_id
			WHERE
				network_client_owner.client_id = $1 AND
				network_client.network_id = $2
		`,
		clientId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&marks.adminRefused, &marks.strictExp, &marks.declaresNoEgress, &marks.aclEnforcing, &marks.forwardOnly))
		}
	})
	return
}

// A new client's owner row (§7.7), written at its mint and deleted with it.
type clientOwnerInsert struct {
	// the user who owns an untagged client; nil for a tagged one
	ownerUserId *server.Id
	// the member whose device it is: the owner's user id in a personal network
	// (§7.5); nil for a tagged client
	memberId *server.Id
	// a tagged client's admitting member (§7.7), mirrored from SponsorSet later
	sponsorUserId *server.Id
	// the auth key it enrolled with, nil for any other mint
	authKeyId *server.Id
	tagged    bool
	ephemeral bool
	marks     clientMarks
	// enroll's Ed25519 key (plan-TEAM-enroll-client-key), nil for any other mint
	clientPublicKey []byte
}

// Writes a new client's owner row. The caller checked the marks.
// client_public_key is MG1's column and forward_only MG8's, so a row that has
// either needs its group.
func insertClientOwnerInTx(ctx context.Context, tx server.PgTx, clientId server.Id, row *clientOwnerInsert) {
	columns := []string{
		"client_id",
		"owner_user_id",
		"member_id",
		"sponsor_user_id",
		"auth_key_id",
		"tagged",
		"ephemeral",
		"admin_refused",
		"strict_exp",
		"declares_no_egress",
		"acl_enforcing",
	}
	values := []any{
		clientId,
		row.ownerUserId,
		row.memberId,
		row.sponsorUserId,
		row.authKeyId,
		row.tagged,
		row.ephemeral,
		row.marks.adminRefused,
		row.marks.strictExp,
		row.marks.declaresNoEgress,
		row.marks.aclEnforcing,
	}
	if row.clientPublicKey != nil {
		if !server.SidecarMg1Linked() {
			panic(errors.New("an owner row's client_public_key needs MG1"))
		}
		columns = append(columns, "client_public_key")
		values = append(values, row.clientPublicKey)
	}
	if row.marks.forwardOnly {
		if !server.SidecarMg8Linked() {
			panic(errors.New("an owner row's forward_only needs MG8"))
		}
		columns = append(columns, "forward_only")
		values = append(values, true)
	}
	placeholders := make([]string, len(columns))
	for i := range columns {
		placeholders[i] = "$" + strconv.Itoa(i+1)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`INSERT INTO network_client_owner (`+strings.Join(columns, ", ")+`) VALUES (`+strings.Join(placeholders, ", ")+`)`,
		values...,
	))
}

const (
	clientMarksUnavailableMessage = "This server cannot mark a client yet."
	clientMarksImmutableMessage   = "A client's marks are assigned at creation and cannot be changed."
	// §7.7: an ephemeral client is minted new, with its lease (ephemeralMintAdmitted)
	clientEphemeralNewMessage = "Only a new top-level client, or a sidecar's own child that provides no egress, can be ephemeral."
	// QD-1421: an egress window is a sidecar's child with no no-egress claim,
	// never a forwarding, ephemeral or proxy client
	clientEgressWindowMessage = "An egress window is a child of a sidecar's own client, with no other mark."
	// QD-1699: a new top-level client's no-egress claim lasts its life, which
	// only a strict_exp client's tokens are held to
	clientNoEgressStrictExpMessage = "Only a sidecar client that keeps strict_exp can declare no egress."
	// an auth key that does not admit: unknown, expired or spent, said alike
	networkEnrollAuthKeyInvalidMessage = "The auth key is not valid."
	// D-TRUST-3: until stage 2 is live, a strict_exp client exists only in a
	// network sidecar.yml's preview_networks lists (SidecarPreviewAllowed)
	clientStrictExpNotPreviewMessage = SidecarPreviewRefusedMessage
	// the preview refusal's code, the one both routes answer it with: in
	// auth-client's error object and enroll's 403 (owner decision 326)
	clientStrictExpNotPreviewCode = NetworkEnrollCodeNotPreview
	// a hosted proxy's host mints its token with no mark, so a strict_exp client
	// never has one
	clientStrictExpProxyMessage = "A sidecar client cannot host a proxy."
)

// An egress window's marks (QD-1421, owner decision 797; DESIGN.md 20.8): its
// parent's, a sidecar's own strict_exp client that is no forwarding client,
// less the no-egress declaration, which every other child inherits; or the
// refusal's message where the parent is no such client. The owner row the mint
// writes from them is the window's mark apart from a bridge window's: a child
// of a declared no-egress sidecar whose own row declares nothing.
func egressWindowMarks(marks clientMarks, parentMarks clientMarks) (clientMarks, string) {
	if !parentMarks.strictExp || parentMarks.forwardOnly || marks.forwardOnly {
		return clientMarks{}, clientEgressWindowMessage
	}
	marks.declaresNoEgress = false
	return marks, ""
}

// Whether a client's own marks make it an egress window a re-auth may name
// again: a sidecar's strict_exp child that is no forwarding client and declares
// no no-egress, which only egressWindowMarks writes under a declared parent.
func egressWindowReissuable(marks clientMarks, child bool) bool {
	return child && marks.strictExp && !marks.forwardOnly && !marks.declaresNoEgress
}

// Whether a client of networkId is a child, one with a source client; false for
// a top-level client and for one of another network.
func readClientIsChildInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id) (child bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT source_client_id IS NOT NULL
			FROM network_client
			WHERE client_id = $1 AND network_id = $2
		`,
		clientId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&child))
		}
	})
	return
}

// Why a mint of a client with these marks is refused, with the refusal's code,
// or "" for both. Every mint that ends in a strict_exp token asks, an inherited
// mark included. Only the preview refusal has a code (not_preview), which a
// client reads in place of the message; the proxy refusal has none.
func refuseClientMarks(networkId server.Id, marks clientMarks, proxy bool) (message string, code string) {
	if !marks.strictExp {
		return "", ""
	}
	if !SidecarPreviewAllowed(networkId) {
		return clientStrictExpNotPreviewMessage, clientStrictExpNotPreviewCode
	}
	if proxy {
		return clientStrictExpProxyMessage, ""
	}
	return "", ""
}

// Raises the refusal of a limited sign-in that asks for a sidecar's client, a new
// one or one the network has: setting up a device asks for a recent sign-in
// (session/limited_sign_in.go). The mint answers it as 403 sign_in_again
// (recoverSessionRefusal), and its transaction rolls back. A sidecar's own
// credential is never a limited sign-in, so its renewals and its children pass,
// and so does an auth key's enrollment.
func refuseLimitedSignInMarks(clientSession *session.ClientSession, marks clientMarks) {
	if marks.strictExp && clientSession.LimitedSignIn() {
		server.Raise(session.SignInAgainRequired())
	}
}

// The client has no key a proof could be checked against.
var ErrClientProofKeyNotBound = errors.New("Client has no bound key.")

// The key that proves a strict_exp bearer's ClientKey (§7.4): the client's newest
// sidecar_identity_binding key, else the client_public_key POST /network/enroll
// stored in its owner row (plan-TEAM-enroll-client-key); with neither, refused.
//
// The binding's key is GetClientBindingKey's, which refuses an older
// generation's. The owner row's column is MG1's, so a binary without MG1 reads
// the binding alone, and a client with no binding has no key there. A read that
// fails is ErrClientKeyUnread, never ErrClientProofKeyNotBound: a proof is
// refused either way, but only the second is the client's fault.
func ClientProofPublicKey(ctx context.Context, clientId server.Id) (ed25519.PublicKey, error) {
	clientPublicKey, err := GetClientBindingKey(ctx, clientId)
	if err == nil && len(clientPublicKey) == ed25519.PublicKeySize {
		return ed25519.PublicKey(clientPublicKey), nil
	}
	if errors.Is(err, ErrClientKeyUnread) {
		return nil, err
	}
	if !server.SidecarMg1Linked() {
		return nil, ErrClientProofKeyNotBound
	}
	enrolledKey, found, err := getEnrolledClientPublicKey(ctx, clientId)
	if err != nil {
		return nil, err
	}
	if !found || len(enrolledKey) != ed25519.PublicKeySize {
		return nil, ErrClientProofKeyNotBound
	}
	return ed25519.PublicKey(enrolledKey), nil
}

// The client_public_key its enrollment stored, false for none, ErrClientKeyUnread where it could not be read.
func getEnrolledClientPublicKey(ctx context.Context, clientId server.Id) (clientPublicKey []byte, found bool, err error) {
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT client_public_key FROM network_client_owner WHERE client_id = $1 AND client_public_key IS NOT NULL`,
				clientId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&clientPublicKey))
					found = true
				}
			})
		})
	}); r != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrClientKeyUnread, r)
	}
	return
}

// The client_public_key its enrollment stored, read in tx, nil for none: a
// binding of the client must name exactly it (plan-TEAM-enroll-client-key).
func getEnrolledClientPublicKeyInTx(ctx context.Context, tx server.PgTx, clientId server.Id) []byte {
	if !server.SidecarMg1Linked() {
		return nil
	}
	var clientPublicKey []byte
	result, err := tx.Query(
		ctx,
		`SELECT client_public_key FROM network_client_owner WHERE client_id = $1`,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&clientPublicKey))
		}
	})
	return clientPublicKey
}

// §7.8's enrollment (R-TEAM-5, R-TEAM-6, D-TEAM-5, D-TEAM-22, I-6, I-13):
// POST /network/enroll creates a sidecar's top-level client from an auth key,
// with no credential but the key. The mint is the key creator's, through
// authNetworkClientWithParentState's path, and in its transaction it spends one
// of the key's uses (ConsumeAuthKeyInTx), writes the client's owner row and,
// for an ephemeral key, its lease and close capability.
//
//	marks     an enrolled client is a sidecar's: admin_refused and strict_exp
//	          whatever the request says (I-6, D-TEAM-14), so outside
//	          sidecar.yml's preview_networks it is refused (D-TRUST-3)
//	creator   every key mints on its creator's sign-in in the key's network,
//	          tagged and ephemeral ones too: a personal network's owner, whose
//	          credential names no member, or a team's live membership, whose
//	          member_id the credential carries (§7.5). The mint's transaction
//	          checks that sign-in, orders the spend with the membership's
//	          removal, and requires the key's creator to be the sign-in's user,
//	          a tagged client's sponsor. A creator with no sign-in there,
//	          removed, JIT pending or past its reauth_deadline, holds no key
//	          any longer (§7.10), so its key answers auth_key_invalid, and so
//	          does one whose sign-in ends before the mint's transaction
//	role      a tagged or pre-approved key reaches what its creator's role
//	          allows now, not what it allowed when the key was made (QD-1199):
//	          a team's creator whose role, as network_member mirrors it from
//	          the log, no longer holds the keys permission authKeyReachOf asked
//	          at creation, an Admin a signed AdminSet demoted, holds no such
//	          key any longer, so its key answers auth_key_invalid. It is read
//	          before an admission posts anything and again under the
//	          membership's lock in the mint's transaction, which orders the
//	          spend with the role mirror's write, so a demotion that lands
//	          between the two refuses the mint and spends nothing. One that
//	          lands after the first read and before an admission's append
//	          still lets that admission post, as a removal there would, the
//	          log taking it on its Delegation's signature alone. An untagged
//	          key, which every role makes for its own devices, is unaffected
//	          by the role, and a personal network's owner holds every
//	          permission
//	token     names the creator's sign-in, but a team's tagged client's names
//	          the team's own identity, its owner of record (admin_user_id),
//	          with no member_id (QD-1194): the client is the network's, not
//	          the member's (owner decision 83), so its credential outlives its
//	          sponsor's membership. The state check takes a credential naming
//	          the owner of record only as a client credential of such a tagged
//	          lineage, and refuses every other (session.ValidateByJwtState). A
//	          team's untagged client, ephemeral or not, is its creator's member
//	          device, and its token names the membership
//	owner     untagged, ephemeral or not: the key's creator owns it, its
//	          member the creator's membership in a team, its user in a personal
//	          network; tagged: no owner, the creator its sponsor (§7.7), the
//	          client being the network's, which a removal of the sponsor
//	          leaves active (owner decision 83)
//	genesis   a tagged or ephemeral enrollment before the network's base 1
//	          answers no_genesis, so base 1's signer is never one (§7.9's who);
//	          on Community, a network whose log is in a local store
//	          (NetworkLogLocal), none does: api holds no log to wait on, the
//	          store's Genesis being the store's (§7.8's enroll row, D-TEAM-38)
//	bundle    the request has no field for a key's #<bundle>: a bearer holding
//	          "#", or a urn_ API key, is refused, its text never logged or
//	          answered back (D-TEAM-22)
//	admission a pre-approved key's enrollment may carry its device's own
//	          SidecarAdmit, signed by the key's Delegation, which api appends
//	          to the log before the mint (sidecar_admission_model.go,
//	          TEAM-M2-16); on Community it is refused 409 local_store, api
//	          having no log to append it to, before anything is spent
//
// The client starts unadmitted (approval_state pending): admission is the
// config repo's SidecarAdmit, never api's (§7.9). With an admission that
// landed, the answer says approved, naming what the log already holds.

// The approval state of a client an enrollment mints with no admission:
// admission happens in the config repo, not here.
const NetworkEnrollApprovalStatePending = "pending"

// The approval state of a client whose enrollment carried an admission that
// landed in the log at the tip.
const NetworkEnrollApprovalStateApproved = "approved"

// The codes of POST /network/enroll's refusals, as SidecarApi reads them
// (sidecar's identity_credential.go and sidecartest's fake api).
const (
	NetworkEnrollCodeBadRequest     = "bad_request"
	NetworkEnrollCodeAuthKeyInvalid = "auth_key_invalid"
	// D-TRUST-3's preview refusal (questions/core-m1-08-enroll-preview-code.md)
	NetworkEnrollCodeNotPreview = "not_preview"
	// §7.9: a tagged or ephemeral enrollment before base 1
	NetworkEnrollCodeNoGenesis   = "no_genesis"
	NetworkEnrollCodeRefused     = "refused"
	NetworkEnrollCodeUnavailable = "unavailable"
	// §7.8's Community enroll row (D-TEAM-38): an admission for a network
	// whose log is in a local store, which api cannot append to
	NetworkEnrollCodeLocalStore = ConfigLogCodeLocalStore
)

// Tunables of POST /network/enroll's request at the mint.
type NetworkEnrollRequestSettings struct {
	// The longest device_spec an enrollment takes, in bytes: 256, the width of
	// network_client.device_spec, so a longer one is refused 400 before the
	// mint rather than failing its insert. Non-positive takes no device_spec,
	// so every enrollment is refused.
	DeviceSpecMaxLength int
	// How long after its mint an enrollment asked again, by the same key and for
	// the same client_public_key, is answered with the client it made, which has
	// not bound yet: 10 min, past any device's own tries of one enrollment. It
	// also allows for the minting host's clock, whose time the client's id
	// holds. Non-positive answers none again.
	RepeatWindow time.Duration
}

// The defaults, a fresh value each call.
func DefaultNetworkEnrollRequestSettings() *NetworkEnrollRequestSettings {
	return &NetworkEnrollRequestSettings{
		DeviceSpecMaxLength: 256,
		RepeatWindow:        10 * time.Minute,
	}
}

// What POST /network/enroll takes (§7.8). It has no field for an auth key's
// #<bundle>, and prints without the key (String).
type NetworkEnrollArgs struct {
	// The key's bearer, ur-authkey-<id>-<secret> or <id>-<secret>. One holding
	// "#" or naming a urn_ API key is refused, its text never logged or
	// answered back.
	AuthKey string `json:"auth_key"`
	// The new client's Ed25519 public key, 32 bytes, which a strict_exp proof
	// is checked against until the client binds (plan-TEAM-enroll-client-key).
	ClientPublicKey []byte `json:"client_public_key"`
	DeviceSpec      string `json:"device_spec"`
	// §20.8's declaration.
	DeclaresNoEgress bool `json:"declares_no_egress,omitempty"`
	// §7.4's marks, which a sidecar always sends; an enrolled client carries
	// both whatever these say.
	AdminRefused bool `json:"admin_refused,omitempty"`
	StrictExp    bool `json:"strict_exp,omitempty"`
	// A pre-approved key's admission: the device's own Signed SidecarAdmit,
	// verbatim, which the key's Delegation signed (§7.8). api appends it to
	// the log before the mint.
	Admission []byte `json:"admission,omitempty"`
}

// Never the key.
func (self *NetworkEnrollArgs) String() string {
	return "NetworkEnrollArgs{device_spec " + strconv.Quote(self.DeviceSpec) + "}"
}

// As String, for %#v.
func (self *NetworkEnrollArgs) GoString() string {
	return self.String()
}

// What POST /network/enroll answers (§7.8). It prints without the token or
// the capability (String).
type NetworkEnrollResult struct {
	ByClientJwt   string    `json:"by_client_jwt"`
	ClientId      server.Id `json:"client_id"`
	ApprovalState string    `json:"approval_state"`
	// Always true: a sidecar keeps its keychain only when this confirms it.
	AdminRefused bool `json:"admin_refused"`
	// An ephemeral key's mint returns its close capability once, here.
	Close string `json:"close,omitempty"`
}

// Never the token or the capability.
func (self *NetworkEnrollResult) String() string {
	return "NetworkEnrollResult{client " + self.ClientId.String() + "}"
}

// As String, for %#v.
func (self *NetworkEnrollResult) GoString() string {
	return self.String()
}

// An enrollment's refusal: RaiseHttpError answers its status with
// {"error": message, "code": code}, and its text holds no request value.
type NetworkEnrollRefusal struct {
	Status  int
	Code    string
	Message string
	// for a 429, whole seconds until the caller may try again
	RetryAfter int
}

func (self *NetworkEnrollRefusal) Error() string {
	return fmt.Sprintf("%d %s", self.Status, self.Message)
}

// The coded body, the server's refusal shape.
func (self *NetworkEnrollRefusal) HttpErrorResultBody() any {
	return map[string]string{
		"error": self.Message,
		"code":  self.Code,
	}
}

// The Retry-After header's seconds; zero for none.
func (self *NetworkEnrollRefusal) RetryAfterSeconds() int {
	return self.RetryAfter
}

func newNetworkEnrollRefusal(status int, code string, message string) *NetworkEnrollRefusal {
	return &NetworkEnrollRefusal{Status: status, Code: code, Message: message}
}

// What an enrollment adds to authNetworkClientWithParentState's mint.
type networkClientEnrollment struct {
	// the bearer, spent in the mint's transaction
	bearer      string
	authKeyId   server.Id
	declaresKey []byte
	// the key creator's live membership at enrollment in a team, whose
	// credential the mint runs on whatever the key is; nil in a personal
	// network
	memberId *server.Id
	// the key is tagged or pre-approved, as read before the mint, so in a team
	// the membership's role or rights must still hold the keys permission when
	// the key is spent (QD-1199)
	needsKeysPermission bool
	// the key is tagged and its creator's member owned each of ownedTagIds
	// under the network's tagOwners when the enrollment read the log, so a role
	// holding keys for owned tags holds the key too (§7.5's Network admin)
	tagsOwned   bool
	ownedTagIds [][]byte
	// what the client's token names when it is not the creator's sign-in the
	// mint runs on: a team's tagged client is minted on the team's owner of
	// record, with no member_id (QD-1194). nil for every other enrollment
	credential *session.ByJwt
	// the least id a client may have that an earlier try of this enrollment
	// minted (NetworkEnrollRequestSettings.RepeatWindow), nil for an enrollment
	// that is answered no client again
	repeatMinClientId *server.Id
	// the client an earlier try minted, whose answer the caller never had: the
	// one this enrollment reissues, spending nothing. nil for a new client
	mintedClientId *server.Id
	// set in the mint's transaction: the key it spent, or why it spent none
	authKey *NetworkAuthKey
	refusal error
}

// consume's answer where an earlier try of this enrollment committed while this
// one waited for the key: nothing is spent or written, and mintedClientId is
// that try's client. Never the caller's to see.
var errEnrollmentMinted = errors.New("an earlier try of the enrollment minted its client")

// The client an earlier try of an enrollment by authKeyId for clientPublicKey
// minted, no id below minClientId, while it is active and no binding names it;
// nil for none. The mint spends one of the key's uses, often its only one, and
// a device that never heard the answer has nothing else to enroll with: without
// this one dropped connection left a single-use key spent and its device out.
// It widens nothing. Its caller holds the whole bearer, the token is worth
// nothing without a proof by the private half of clientPublicKey, which the
// first try named, and a client that has bound is answered to no one again.
func getUnboundEnrolledClient(ctx context.Context, conn server.PgCanQuery, networkId server.Id, authKeyId server.Id, clientPublicKey []byte, minClientId server.Id) (clientId *server.Id) {
	// the id bound keeps the read to the network's newest clients, on
	// network_client_network_id_active_client_id
	result, err := conn.Query(
		ctx,
		`
			SELECT network_client.client_id
			FROM network_client
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				network_client.network_id = $1 AND
				network_client.active = true AND
				network_client.client_id >= $2 AND
				network_client_owner.auth_key_id = $3 AND
				network_client_owner.client_public_key = $4 AND
				NOT EXISTS (
					SELECT 1 FROM sidecar_identity_binding
					WHERE sidecar_identity_binding.client_id = network_client.client_id
				)
			ORDER BY network_client.client_id DESC
			LIMIT 1
		`,
		networkId,
		minClientId,
		authKeyId,
		clientPublicKey,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var found server.Id
			server.Raise(result.Scan(&found))
			clientId = &found
		}
	})
	return
}

// Checks an enrollment asked again in its reissue's transaction, spending
// nothing: the creator and the key must stand as for a mint, the key's last use
// aside, which the first try took, and the client must still be the one that
// try made and unbound. The key's row stays locked, as the mint locks it.
func (self *networkClientEnrollment) stand(ctx context.Context, tx server.PgTx, creator *session.ByJwt) error {
	if err := self.requireCreatorInTx(ctx, tx, creator); err != nil {
		return err
	}
	authKey, err := lockAuthKeyInTx(ctx, tx, self.bearer)
	if err != nil {
		return err
	}
	if self.repeatMinClientId == nil || self.mintedClientId == nil {
		return ErrAuthKeySpent
	}
	minted := getUnboundEnrolledClient(ctx, tx, creator.NetworkId, authKey.AuthKeyId, self.declaresKey, *self.repeatMinClientId)
	if minted == nil || *minted != *self.mintedClientId {
		return ErrAuthKeySpent
	}
	self.authKey = authKey
	return nil
}

// Spends the key, first ordering a team mint with a removal or
// reauthentication of the exact membership the creator's credential carries,
// and with the mirror's write of its role and rights: one that ended refuses the
// key, as the removal ended the creator's keys (§7.10), and so do a role and
// rights that no longer hold the keys permission a tagged or pre-approved key
// needs (QD-1199), or for a tagged key whose tags the creator owned, keys for owned
// tags, each before the spend, so a refusal writes nothing. The tags' owners
// are the log's, read before the mint and not again here, so a save taking
// the creator off a tag's tagOwners between that read and the spend leaves
// this one mint: its client is tagged, and admitted only under a tag owner's,
// an admin's or a Delegation's signature, which the log judges (§7.9's scoped
// row). creator is the creator's sign-in, never the owner of record a tagged
// client's token names. errEnrollmentMinted, spending nothing, where an earlier
// try of this enrollment holds its client already: the key's lock orders the
// two, so tries in flight together make one client.
func (self *networkClientEnrollment) consume(ctx context.Context, tx server.PgTx, creator *session.ByJwt) (*NetworkAuthKey, error) {
	if err := self.requireCreatorInTx(ctx, tx, creator); err != nil {
		return nil, err
	}
	if self.repeatMinClientId != nil {
		standing, err := lockAuthKeyInTx(ctx, tx, self.bearer)
		if err != nil {
			return nil, err
		}
		if minted := getUnboundEnrolledClient(ctx, tx, creator.NetworkId, standing.AuthKeyId, self.declaresKey, *self.repeatMinClientId); minted != nil {
			self.mintedClientId = minted
			return nil, errEnrollmentMinted
		}
	}
	authKey, err := ConsumeAuthKeyInTx(ctx, tx, self.bearer)
	if err != nil {
		return nil, err
	}
	// the role was checked for the marks read before the mint, and the owners
	// for its tags; a key's tags and pre-approval never change, so a
	// difference rolls the spend back
	if (0 < len(authKey.TagIds) || authKey.PreApproved) != self.needsKeysPermission {
		return nil, errors.New("an auth key changed its tags or pre-approval")
	}
	if self.tagsOwned && !slices.EqualFunc(authKey.TagIds, self.ownedTagIds, bytes.Equal) {
		return nil, errors.New("an auth key changed its tags")
	}
	return authKey, nil
}

// consume's check of a team key's creator, in the mint's transaction: the exact
// membership the creator's credential carries is live and its role and rights
// still hold the key, its row held until the mint commits. ErrAuthKeyRefused
// otherwise, with nothing written. A personal network's key names no member.
func (self *networkClientEnrollment) requireCreatorInTx(ctx context.Context, tx server.PgTx, creator *session.ByJwt) error {
	if self.memberId != nil {
		rows, err := tx.Query(ctx, `SELECT role, rights FROM network_member
			WHERE network_id = $1 AND user_id = $2 AND member_id = $3 AND NOT pending
				AND (reauth_deadline IS NULL OR reauth_deadline > $4) FOR SHARE`,
			creator.NetworkId, creator.UserId, *self.memberId, server.NowUtc())
		live := false
		var access NetworkMemberAccess
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&access.Role, &access.Rights))
				live = true
			}
		})
		if !live || !networkEnrollCreatorPermits(self.needsKeysPermission, self.tagsOwned, access) {
			return ErrAuthKeyRefused
		}
	}
	return nil
}

// Whether a team's key creator with access, as network_member mirrors it, still
// holds its key (QD-1199): one that needsKeysPermission, tagged or pre-approved,
// while the role or the rights hold RolePermissionKeys, which authKeyReachOf
// asked at the key's creation, or, for a tagged key whose every tag the
// creator's member owns under the network's tagOwners (tagsOwned, the log's
// word), while it holds RolePermissionOwnedTagKeys (§7.5's Network admin),
// so a role this build does not know holds none; an untagged one, which every
// role makes for its own devices, whatever the role.
func networkEnrollCreatorPermits(needsKeysPermission bool, tagsOwned bool, access NetworkMemberAccess) bool {
	return !needsKeysPermission || access.Permits(RolePermissionKeys) || tagsOwned && access.Permits(RolePermissionOwnedTagKeys)
}

// The owner row of the client the enrollment mints, from the key it spent.
func (self *networkClientEnrollment) ownerRow(marks clientMarks) *clientOwnerInsert {
	authKeyId := self.authKey.AuthKeyId
	creatorUserId := self.authKey.CreatorUserId
	row := &clientOwnerInsert{
		authKeyId:       &authKeyId,
		tagged:          0 < len(self.authKey.TagIds),
		ephemeral:       self.authKey.Ephemeral,
		marks:           marks,
		clientPublicKey: self.declaresKey,
	}
	if row.tagged {
		// a tagged client has no owner, and is the network's, not the
		// member's (owner decision 83); its admitting member sponsors it (§7.7)
		row.sponsorUserId = &creatorUserId
	} else {
		// the creator's own device, ephemeral or not: its member is the
		// creator's membership in a team, its user in a personal network (§7.5)
		row.ownerUserId = &creatorUserId
		row.memberId = self.memberId
		if row.memberId == nil {
			row.memberId = &creatorUserId
		}
	}
	return row
}

// Called in an enrollment's mint transaction just before it spends its key:
// the barrier racing enrollments wait at. nil in production.
var Testing_EnrollBeforeConsume func()

// Called once an enrollment has read its key creator's sign-in and before the
// mint's transaction: where a test ends the creator's membership. nil in
// production.
var Testing_EnrollAfterSignIn func()

// What an enrollment reads of its key before the mint: the network and creator
// the mint is for, and whether the key is tagged or ephemeral. No lock and no
// secret check: the mint's ConsumeAuthKeyInTx is the authority, and a key that
// moved on meanwhile refuses there.
type networkEnrollKey struct {
	networkId   server.Id
	networkName string
	// the network's admin_user_id: in a team its owner of record, which a
	// tagged key's client is minted on (QD-1194). It never changes (D-TEAM-2)
	ownerOfRecordUserId server.Id
	creatorUserId       server.Id
	// the key's opaque tag ids, none for an untagged key
	tagIds      [][]byte
	tagged      bool
	ephemeral   bool
	preApproved bool
}

// Whether the key reaches past its creator's own devices, tagged or
// pre-approved: what only a creator whose role holds RolePermissionKeys
// makes (authKeyReachOf), or for a tagged key one whose role holds keys for
// owned tags and whose member owns each tag, and holds while its role still
// does (QD-1199).
func (self *networkEnrollKey) needsKeysPermission() bool {
	return self.tagged || self.preApproved
}

// The key authKeyId as it stands with its network, nil for one that is revoked or was never made.
func readNetworkEnrollKey(ctx context.Context, authKeyId server.Id) *networkEnrollKey {
	return readNetworkEnrollKeyWhere(ctx, "network_auth_key.auth_key_id = $1", authKeyId)
}

// The key that minted clientId in networkId, as readNetworkEnrollKey reads one:
// nil for a client no key of that network minted, and for a key that is revoked
// or whose creator was removed, whose row is gone.
func readNetworkEnrollKeyOfClient(ctx context.Context, networkId server.Id, clientId server.Id) *networkEnrollKey {
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() {
		return nil
	}
	return readNetworkEnrollKeyWhere(ctx, `network_auth_key.network_id = $1 AND network_auth_key.auth_key_id = (
		SELECT network_client_owner.auth_key_id
		FROM network_client_owner
		INNER JOIN network_client ON network_client.client_id = network_client_owner.client_id
		WHERE network_client_owner.client_id = $2 AND network_client.network_id = $1 AND network_client.active
	)`, networkId, clientId)
}

// The one key where picks, a condition of this file's own with args as its parameters, nil for none.
func readNetworkEnrollKeyWhere(ctx context.Context, where string, args ...any) (key *networkEnrollKey) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_auth_key.network_id,
					network.network_name,
					network.admin_user_id,
					network_auth_key.creator_user_id,
					network_auth_key.tag_ids,
					network_auth_key.ephemeral,
					network_auth_key.pre_approved
				FROM network_auth_key
				INNER JOIN network ON network.network_id = network_auth_key.network_id
				WHERE `+where,
			args...,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				key = &networkEnrollKey{}
				server.Raise(result.Scan(&key.networkId, &key.networkName, &key.ownerOfRecordUserId, &key.creatorUserId, &key.tagIds, &key.ephemeral, &key.preApproved))
				key.tagged = 0 < len(key.tagIds)
			}
		})
	})
	return
}

// The key's creator as it holds the key now, nil for one that holds it no
// longer: its sign-in in the key's network, for every key, tagged and ephemeral
// ones included, in a team its live membership (the header's creator row), and
// a team's tagged or pre-approved key only while that membership's role reaches
// so far (its role row). tagsOwned is a tagged key whose creator's role holds
// keys for owned tags and not the keys permission (§7.5's Network admin), whose
// member owns each of its tags under the network's tagOwners at the log's
// newest verified state, read here with no Postgres connection held; a log that
// cannot be read is the error.
func networkEnrollKeyCreator(ctx context.Context, key *networkEnrollKey) (signIn *NetworkSignIn, tagsOwned bool, returnErr error) {
	signIn = ResolveNetworkSignIn(ctx, key.creatorUserId, key.networkId, server.NowUtc())
	if signIn == nil {
		return nil, false, nil
	}
	if signIn.MemberId != nil && key.tagged && !signIn.Access().Permits(RolePermissionKeys) && signIn.Access().Permits(RolePermissionOwnedTagKeys) {
		owned, err := authKeyTagsOwnedBy(ctx, key.networkId, *signIn.MemberId, key.tagIds)
		if err != nil {
			return nil, false, err
		}
		tagsOwned = owned
	}
	if signIn.MemberId != nil && !networkEnrollCreatorPermits(key.needsKeysPermission(), tagsOwned, signIn.Access()) {
		return nil, false, nil
	}
	return signIn, tagsOwned, nil
}

// Whether the network's authorization log holds base 1: what a tagged or
// ephemeral enrollment waits for (§7.9's enroll row). A test replaces it.
var networkEnrollHasGenesis = func(ctx context.Context, networkId server.Id) (bool, error) {
	tip, err := ConfigTip(ctx, networkId)
	if err != nil {
		return false, err
	}
	return tip != nil && 1 <= tip.GetVersion(), nil
}

// Whether the network's log is in a local store, Community's (NetworkLogLocal):
// what lifts the genesis rule and refuses an admission. A test replaces it.
var networkEnrollLogLocal = NetworkLogLocal

// Replaces the enrollment's read of a local store, returning a restore
// function. For tests.
func Testing_SetNetworkEnrollLogLocal(logLocal func(ctx context.Context, networkId server.Id) (local bool, inGrace bool, err error)) func() {
	previous := networkEnrollLogLocal
	networkEnrollLogLocal = logLocal
	return func() {
		networkEnrollLogLocal = previous
	}
}

// POST /network/enroll (§7.8): mints the sidecar's top-level client of the
// key's network, as the key's creator, at clientAddress. Every refusal is a
// *NetworkEnrollRefusal or a *QuotaRefusalError, and none holds the key's
// text; any other error is internal.
func EnrollNetworkClient(ctx context.Context, enroll *NetworkEnrollArgs, clientAddress string) (*NetworkEnrollResult, error) {
	return enrollNetworkClientWithSettings(ctx, enroll, clientAddress, DefaultNetworkEnrollRequestSettings())
}

// As EnrollNetworkClient, its request bounded by settings.
func enrollNetworkClientWithSettings(
	ctx context.Context,
	enroll *NetworkEnrollArgs,
	clientAddress string,
	settings *NetworkEnrollRequestSettings,
) (*NetworkEnrollResult, error) {
	if !server.SidecarMg1Linked() {
		return nil, newNetworkEnrollRefusal(http.StatusServiceUnavailable, NetworkEnrollCodeUnavailable, "Enrollment is not available yet.")
	}
	authKeyId, _, err := ParseAuthKeyBearer(enroll.AuthKey)
	switch {
	case errors.Is(err, ErrAuthKeyHoldsBundle), errors.Is(err, ErrAuthKeyIsApiKey):
		return nil, newNetworkEnrollRefusal(http.StatusBadRequest, NetworkEnrollCodeBadRequest, "The auth key is not an auth key's bearer.")
	case err != nil:
		return nil, newNetworkEnrollRefusal(http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid, networkEnrollAuthKeyInvalidMessage)
	}
	if len(enroll.ClientPublicKey) != ed25519.PublicKeySize || enroll.DeviceSpec == "" || settings.DeviceSpecMaxLength < len(enroll.DeviceSpec) {
		return nil, newNetworkEnrollRefusal(http.StatusBadRequest, NetworkEnrollCodeBadRequest, "The client key or device is missing.")
	}
	var admission *networkEnrollAdmission
	if 0 < len(enroll.Admission) {
		admission, err = parseNetworkEnrollAdmission(enroll.Admission)
		if err != nil {
			return nil, newNetworkEnrollRefusal(http.StatusBadRequest, NetworkEnrollCodeBadRequest, "The admission is malformed.")
		}
	}

	key := readNetworkEnrollKey(ctx, authKeyId)
	if key == nil {
		return nil, newNetworkEnrollRefusal(http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid, networkEnrollAuthKeyInvalidMessage)
	}
	if !SidecarPreviewAllowed(key.networkId) {
		return nil, newNetworkEnrollRefusal(http.StatusForbidden, NetworkEnrollCodeNotPreview, SidecarPreviewRefusedMessage)
	}
	// on Community (see the header) api holds no log of the network: it waits
	// for no base 1, and takes no admission. Read only where either rule could
	// apply, so a plain key's enrollment reads nothing more than before
	local := false
	if key.tagged || key.ephemeral || admission != nil {
		local, _, err = networkEnrollLogLocal(ctx, key.networkId)
		if err != nil {
			return nil, newNetworkEnrollRefusal(http.StatusServiceUnavailable, NetworkEnrollCodeUnavailable, "The network's log is unavailable.")
		}
	}
	if admission != nil && local {
		return nil, newNetworkEnrollRefusal(http.StatusConflict, NetworkEnrollCodeLocalStore, "The network's log is held by its local store.")
	}
	if (key.tagged || key.ephemeral) && !local {
		hasGenesis, err := networkEnrollHasGenesis(ctx, key.networkId)
		if err != nil {
			return nil, newNetworkEnrollRefusal(http.StatusServiceUnavailable, NetworkEnrollCodeUnavailable, "The network's log is unavailable.")
		}
		if !hasGenesis {
			return nil, newNetworkEnrollRefusal(http.StatusForbidden, NetworkEnrollCodeNoGenesis, "The network has no genesis yet.")
		}
	}
	// an early refusal once the network's connected devices fill its limit,
	// before an admission is posted: what enrolls here is a device of its own, a
	// computer with ur alone or one in the cloud (owner decision 1515). It
	// reserves nothing: the cap holds at connect, whose gate counts and adds in
	// one step (AdmitNetworkPeer), so enrollments racing below the limit each
	// mint a client the gate then judges
	if room := NetworkDeviceRoom(ctx, key.networkId, nil); !room.Fits(1) {
		return nil, NewQuotaRefusalError(room.Refusal())
	}
	// asked here, before an admission posts anything, and again in the mint's
	// transaction (consume)
	signIn, tagsOwned, err := networkEnrollKeyCreator(ctx, key)
	if err != nil {
		return nil, newNetworkEnrollRefusal(http.StatusServiceUnavailable, NetworkEnrollCodeUnavailable, "The network's log is unavailable.")
	}
	if signIn == nil {
		return nil, newNetworkEnrollRefusal(http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid, networkEnrollAuthKeyInvalidMessage)
	}
	creator := NewNetworkSignInByJwt(signIn, false)
	// a team's tagged client is the network's: its token names the team's
	// owner of record with no member_id, which only a client credential of a
	// tagged lineage passes the state check with (QD-1194). A personal
	// network's names its owner, the creator, as before
	var credential *session.ByJwt
	if key.tagged && signIn.MemberId != nil {
		credential = session.NewByJwt(key.networkId, key.ownerOfRecordUserId, signIn.NetworkName, false, false)
	}
	if hook := Testing_EnrollAfterSignIn; hook != nil {
		hook()
	}
	approvalState := NetworkEnrollApprovalStatePending
	if admission != nil {
		if _, err := landNetworkEnrollAdmission(ctx, enroll.AuthKey, key, admission); err != nil {
			return nil, err
		}
		approvalState = NetworkEnrollApprovalStateApproved
	}

	creatorSession := session.NewLocalClientSession(
		ctx,
		clientAddress,
		creator,
	)
	defer creatorSession.Cancel()
	enrollment := &networkClientEnrollment{
		bearer:              enroll.AuthKey,
		authKeyId:           authKeyId,
		declaresKey:         bytes.Clone(enroll.ClientPublicKey),
		memberId:            creator.MemberId,
		needsKeysPermission: key.needsKeysPermission(),
		tagsOwned:           tagsOwned,
		credential:          credential,
	}
	if tagsOwned {
		enrollment.ownedTagIds = key.tagIds
	}
	// one whose first try's answer was lost is answered that try's client, ahead
	// of the mint, whose client limits the first one already counts against. An
	// admission goes into the log before its mint, and is not asked again
	if admission == nil && 0 < settings.RepeatWindow {
		minClientId := mintMillisClientId(server.NowUtc().Add(-settings.RepeatWindow).UnixMilli())
		enrollment.repeatMinClientId = &minClientId
		server.Db(ctx, func(conn server.PgConn) {
			enrollment.mintedClientId = getUnboundEnrolledClient(ctx, conn, key.networkId, authKeyId, enroll.ClientPublicKey, minClientId)
		})
	}
	mint := func() (*AuthNetworkClientResult, error) {
		return authNetworkClientWithParentState(&AuthNetworkClientArgs{
			ClientId:         enrollment.mintedClientId,
			DeviceSpec:       enroll.DeviceSpec,
			AdminRefused:     true,
			StrictExp:        true,
			DeclaresNoEgress: enroll.DeclaresNoEgress,
			enrollment:       enrollment,
		}, creatorSession, nil, false)
	}
	reissued := enrollment.mintedClientId != nil
	result, err := mint()
	if err == nil && result == nil && !reissued && enrollment.mintedClientId != nil {
		// the first try committed while this one waited for the key
		result, err = mint()
	}
	if err != nil {
		return nil, err
	}
	if enrollment.refusal != nil {
		return nil, newNetworkEnrollRefusal(http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid, networkEnrollAuthKeyInvalidMessage)
	}
	if result == nil || result.Error != nil {
		switch {
		case result != nil && result.Error.quotaRefusal() != nil:
			// the limit filled since the check above, or the network made as many
			// clients as it may
			return nil, NewQuotaRefusalError(result.Error.quotaRefusal())
		case result != nil && result.Error.ClientLimitExceeded:
			return nil, &NetworkEnrollRefusal{Status: http.StatusTooManyRequests, Code: NetworkEnrollCodeRefused, Message: "The network is at its client limit."}
		case result != nil && result.Error.Code == clientStrictExpNotPreviewCode:
			// the mint's own preview check refused, the list having changed
			// since the check above: told by its code, never its text
			return nil, newNetworkEnrollRefusal(http.StatusForbidden, NetworkEnrollCodeNotPreview, SidecarPreviewRefusedMessage)
		}
		return nil, newNetworkEnrollRefusal(http.StatusForbidden, NetworkEnrollCodeRefused, "The enrollment is refused.")
	}
	if result.ByClientJwt == nil || result.ClientId == nil || !result.AdminRefused || !result.StrictExp {
		return nil, errors.New("an enrollment minted no sidecar client")
	}
	return &NetworkEnrollResult{
		ByClientJwt:   *result.ByClientJwt,
		ClientId:      *result.ClientId,
		ApprovalState: approvalState,
		AdminRefused:  true,
		Close:         result.Close,
	}, nil
}

// Whether the client's owner row, or that of the client it is a child of, marks
// it tagged or ephemeral, neither of which may sign its network's genesis (§7.9's
// who): a child is as lasting as the client that minted it. False for clients
// with no owner row and in a binary that does not link MG0; an error is the
// caller's to refuse on.
func ClientTaggedOrEphemeral(ctx context.Context, clientId server.Id) (taggedOrEphemeral bool, returnErr error) {
	if !server.SidecarMg0Linked() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT COALESCE(bool_or(tagged OR ephemeral), false)
					FROM network_client_owner
					WHERE client_id = $1 OR client_id = (SELECT source_client_id FROM network_client WHERE client_id = $1)
				`,
				clientId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&taggedOrEphemeral))
				}
			})
		})
	}); r != nil {
		return false, fmt.Errorf("client owner: %v", r)
	}
	return
}

// Who a client is by its owner row alone, where no log of its network is here
// to say it: the member whose device it is, or a tagged client's admitting
// user. Neither is set for a client with neither.
type ClientOwner struct {
	// the member whose device it is, nil for a tagged client
	MemberId *server.Id
	// a tagged client's admitting user, nil for any other
	SponsorUserId *server.Id
	Tagged        bool
	Ephemeral     bool
}

// The network's client's owner row, nil for a client that has none or is
// another network's, and in a binary that does not link MG0; an error for a
// read that failed.
func GetClientOwner(ctx context.Context, networkId server.Id, clientId server.Id) (owner *ClientOwner, returnErr error) {
	if !server.SidecarMg0Linked() {
		return nil, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			owner = nil
			result, err := conn.Query(
				ctx,
				`
					SELECT
						network_client_owner.member_id,
						network_client_owner.sponsor_user_id,
						network_client_owner.tagged,
						network_client_owner.ephemeral
					FROM network_client_owner
					INNER JOIN network_client ON network_client.client_id = network_client_owner.client_id
					WHERE
						network_client_owner.client_id = $1 AND
						network_client.network_id = $2
				`,
				clientId,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					owner = &ClientOwner{}
					server.Raise(result.Scan(&owner.MemberId, &owner.SponsorUserId, &owner.Tagged, &owner.Ephemeral))
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("client owner: %v", r)
	}
	return
}

// Replaces the check of a network's base 1, returning a restore function, for
// tests that enroll a tagged or ephemeral key with no log.
func Testing_SetNetworkEnrollHasGenesis(hasGenesis func(ctx context.Context, networkId server.Id) (bool, error)) func() {
	previous := networkEnrollHasGenesis
	networkEnrollHasGenesis = hasGenesis
	return func() {
		networkEnrollHasGenesis = previous
	}
}

// §7.4's forwarding client (TEAM-M8-02; owner decision 197; DESIGN-DETAILS
// 4.2.6's S5): a sidecar S mints F for its app's VPN component with S's own
// client token and S's DPoP proof, naming the component's ClientKey.
//
//	mark     forward_only, which sets admin_refused and strict_exp too and
//	         which F's children, its window clients, inherit; MG8's column
//	source   S's own client, a bound sidecar client of the newest generation:
//	         the bearer is that client and a strict_exp one, so the proof gate
//	         checked its proof (api/route_authz.go's strictExpProofRoutes)
//	key      client_public_key, 32 B, stored in F's owner row (MG1's column):
//	         with no binding it is the key F's own proofs are checked against
//	         (ClientProofPublicKey). Taken only for a new forwarding client
//	repeat   a mint naming a key an active forwarding child of S's client
//	         already holds reissues that client, so a lost answer mints no
//	         second F
//	exchange only the newest active forwarding child of S's current client
//	         speaks for S (ForwardingClientSidecar), so a setup that supersedes
//	         S's forwarding Delegation with other keys, and so mints a new F,
//	         ends the old F's exchange; its window clients never exchange

// The client admin settings' bound, for a forwarding answer too.
var clientForwardOnlyAnswers = newBoundedClientMap[bool](DefaultClientAdminSettings().CachedClientMaxCount)

// Whether the client is a forwarding client or a child of one: its owner row's
// forward_only. False in a binary that does not link MG8, which can mint
// none. An error for a read that failed or a client its network does not hold,
// which every caller refuses on. Each answer is immutable, so it is kept for as
// long as this process can hold it.
func ClientForwardOnly(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
	if !server.SidecarMg8Linked() {
		return false, nil
	}
	if forwardOnly, ok := clientForwardOnlyAnswers.Load(clientId); ok {
		return forwardOnly, nil
	}
	found := false
	forwardOnly := false
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT COALESCE(network_client_owner.forward_only, false)
					FROM network_client
					LEFT JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
					WHERE
						network_client.client_id = $1 AND
						network_client.network_id = $2
				`,
				clientId,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&forwardOnly))
					found = true
				}
			})
		})
	}); r != nil {
		return false, fmt.Errorf("client forward_only: %v", r)
	}
	if !found {
		return false, errors.New("client forward_only: no such client in the network")
	}
	clientForwardOnlyAnswers.Store(clientId, forwardOnly)
	return forwardOnly, nil
}

// Drops this process's forwarding answers, for a test that writes a client's
// rows directly after the client was asked about.
func Testing_ForgetClientForwardOnly() {
	clientForwardOnlyAnswers.Clear()
}

// What a forwarding mint is refused with.
const (
	clientForwardOnlyMinterMessage  = "A forwarding client is minted by its sidecar's own client, with its proof."
	clientForwardOnlyKeyMessage     = "A forwarding client needs its 32-byte client_public_key."
	clientForwardOnlyUnboundMessage = "A forwarding client's source must be a bound sidecar client."
	clientPublicKeyMarkMessage      = "A client_public_key is taken only for a new forwarding client or a sidecar's new child client."
	clientPublicKeyMismatchMessage  = "The client_public_key is not the client's."
)

// What a mint's request asks of forward_only before its transaction (§7.4's
// mark row), with no lock held: a message to refuse with, or, for a repeat
// whose key an active forwarding child of the source already holds, that
// client, which the mint then reissues. A child of a forwarding client inherits
// the mark and names no key. An app's enrollment names its sidecar's key the
// same way, so a mint whose answer was lost does not leave a second client
// (checkKeyedChildMint). A read that fails is the caller's error.
func checkForwardOnlyMint(ctx context.Context, authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) (reuseClientId *server.Id, message string, returnErr error) {
	if !authClient.ForwardOnly {
		if authClient.ClientPublicKey == nil {
			return nil, "", nil
		}
		return checkKeyedChildMint(ctx, authClient, clientSession)
	}
	if authClient.ClientId != nil {
		// a reissue: its marks and key are checked against the client's own in
		// its transaction
		return nil, "", nil
	}
	sourceClientId := authClient.SourceClientId
	callerClientId := clientSession.ByJwt.ClientId
	if sourceClientId == nil || callerClientId == nil || *sourceClientId != *callerClientId || !clientSession.ByJwt.StrictExp {
		return nil, clientForwardOnlyMinterMessage, nil
	}
	networkId := clientSession.ByJwt.NetworkId
	sourceForwardOnly, err := ClientForwardOnly(ctx, networkId, *sourceClientId)
	if err != nil {
		return nil, "", err
	}
	if sourceForwardOnly {
		// F's own child, a window client: the mark is inherited
		if authClient.ClientPublicKey != nil {
			return nil, clientPublicKeyMarkMessage, nil
		}
		return nil, "", nil
	}
	if len(authClient.ClientPublicKey) != ed25519.PublicKeySize {
		return nil, clientForwardOnlyKeyMessage, nil
	}
	if _, err := GetClientBindingKey(ctx, *sourceClientId); err != nil {
		return nil, clientForwardOnlyUnboundMessage, nil
	}
	existing, err := getKeyedChild(ctx, networkId, *sourceClientId, authClient.ClientPublicKey, true)
	if err != nil {
		return nil, "", err
	}
	return existing, "", nil
}

// Whether an ephemeral client may be minted as asked: new, and top-level or a
// sidecar's child for one run of a Go app (DESIGN-COMPUTE.md 58.6). That child
// is minted by the sidecar's own client token for itself, asks to be a
// sidecar's client that provides no egress, and is nothing else. It lives and
// ends as any ephemeral client, and with its parent. That the parent is no
// forwarding client is checked in the mint's transaction, which reads its marks.
func ephemeralMintAdmitted(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) bool {
	if authClient.ClientId != nil {
		return false
	}
	if authClient.SourceClientId == nil {
		return true
	}
	caller := clientSession.ByJwt
	return caller.ClientId != nil && *caller.ClientId == *authClient.SourceClientId && caller.StrictExp &&
		authClient.AdminRefused && authClient.StrictExp && authClient.DeclaresNoEgress &&
		!authClient.ForwardOnly && !authClient.ProvideIntent && authClient.ProxyConfig == nil
}

// A key on a mint without forward_only: the ClientKey of the sidecar an app
// enrolls (§5.6's sdk host row), which a device client's own token mints as its
// new child with both of a sidecar's marks. A repeat for the same key answers
// the client the first one made. Any other request naming a key is refused.
func checkKeyedChildMint(ctx context.Context, authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) (reuseClientId *server.Id, message string, returnErr error) {
	sourceClientId := authClient.SourceClientId
	callerClientId := clientSession.ByJwt.ClientId
	if authClient.ClientId != nil || sourceClientId == nil || callerClientId == nil || *sourceClientId != *callerClientId ||
		!authClient.AdminRefused || !authClient.StrictExp || authClient.EgressWindow || authClient.ProvideIntent || authClient.ProxyConfig != nil ||
		len(authClient.ClientPublicKey) != ed25519.PublicKeySize {
		return nil, clientPublicKeyMarkMessage, nil
	}
	if !keyedChildrenLinked() {
		// no row can hold the key: the client is minted without it, and its
		// binding gives api the key
		return nil, "", nil
	}
	networkId := clientSession.ByJwt.NetworkId
	sourceForwardOnly, err := ClientForwardOnly(ctx, networkId, *sourceClientId)
	if err != nil {
		return nil, "", err
	}
	if sourceForwardOnly {
		return nil, clientPublicKeyMarkMessage, nil
	}
	existing, err := getKeyedChild(ctx, networkId, *sourceClientId, authClient.ClientPublicKey, false)
	if err != nil {
		return nil, "", err
	}
	return existing, "", nil
}

// Whether this binary has the columns a child's key and forward_only are kept
// in, MG1's and MG8's.
func keyedChildrenLinked() bool {
	return server.SidecarMg1Linked() && server.SidecarMg8Linked()
}

// The key a new client's owner row stores: the one its mint named, which
// checkForwardOnlyMint admits only for a new forwarding client or a sidecar's
// child. Nil for every other client, a forwarding client's child included.
func childMintKey(authClient *AuthNetworkClientArgs, parentMarks clientMarks) []byte {
	if parentMarks.forwardOnly || !keyedChildrenLinked() {
		return nil
	}
	return bytes.Clone(authClient.ClientPublicKey)
}

// A reissue naming a key must name the client's own: nil when it names none or
// the client's, else the message to refuse with.
func refuseReissuedClientPublicKeyInTx(ctx context.Context, tx server.PgTx, authClient *AuthNetworkClientArgs) string {
	if authClient.ClientPublicKey == nil {
		return ""
	}
	if !bytes.Equal(getEnrolledClientPublicKeyInTx(ctx, tx, *authClient.ClientId), authClient.ClientPublicKey) {
		return clientPublicKeyMismatchMessage
	}
	return ""
}

// The newest active child of sourceClientId that holds key, a forwarding client
// or none as forwardOnly says, nil for none. The source's children share its
// device, so the read is the device's.
func getKeyedChild(ctx context.Context, networkId server.Id, sourceClientId server.Id, key []byte, forwardOnly bool) (clientId *server.Id, returnErr error) {
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT network_client.client_id
					FROM network_client
					INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
					WHERE
						network_client.device_id = (
							SELECT device_id FROM network_client WHERE client_id = $2 AND network_id = $1
						) AND
						network_client.network_id = $1 AND
						network_client.source_client_id = $2 AND
						network_client.active = true AND
						COALESCE(network_client_owner.forward_only, false) = $4 AND
						network_client_owner.client_public_key = $3
					ORDER BY network_client.create_time DESC, network_client.client_id DESC
					LIMIT 1
				`,
				networkId,
				sourceClientId,
				key,
				forwardOnly,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					var found server.Id
					server.Raise(result.Scan(&found))
					clientId = &found
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("child client by key: %v", r)
	}
	return
}

// The sidecar a forwarding client speaks for at the exchange (§7.8's
// forwarding rule): S, when the client is the newest active forwarding child
// of S's client of the newest generation, bound to S. Nil for any other
// client: an older forwarding client of S's client, which a later setup's
// supersedes, a forwarding client's own child, or one whose source no longer
// is S's current client. An error for a read that failed.
func ForwardingClientSidecar(ctx context.Context, networkId server.Id, clientId server.Id) (sidecarId *server.Id, returnErr error) {
	var sourceClientId *server.Id
	newest := false
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						client.source_client_id,
						client.client_id = (
							SELECT sibling.client_id
							FROM network_client sibling
							INNER JOIN network_client_owner sibling_owner ON sibling_owner.client_id = sibling.client_id
							WHERE
								sibling.device_id = client.device_id AND
								sibling.network_id = client.network_id AND
								sibling.source_client_id = client.source_client_id AND
								sibling.active = true AND
								sibling_owner.forward_only = true
							ORDER BY sibling.create_time DESC, sibling.client_id DESC
							LIMIT 1
						)
					FROM network_client client
					INNER JOIN network_client_owner owner ON owner.client_id = client.client_id
					WHERE
						client.client_id = $1 AND
						client.network_id = $2 AND
						client.active = true AND
						owner.forward_only = true
				`,
				clientId,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					var isNewest *bool
					server.Raise(result.Scan(&sourceClientId, &isNewest))
					newest = isNewest != nil && *isNewest
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("forwarding client: %v", r)
	}
	if sourceClientId == nil || !newest {
		return nil, nil
	}
	// a failed read answers as no binding, which refuses
	if _, err := GetClientBindingKey(ctx, *sourceClientId); err != nil {
		return nil, nil
	}
	view := GetSidecarIdentityByClient(ctx, networkId, *sourceClientId)
	if view == nil {
		return nil, nil
	}
	sidecar := view.SidecarId
	return &sidecar, nil
}
