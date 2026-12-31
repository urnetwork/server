package oauth

// The token exchange's scopes from the projection (§7.8, TEAM-M2-15; R-TEAM-8,
// D-TEAM-8, I-1, I-7, FS-19): the ExchangeScopeSource api installs once it
// hosts §8.9's gate cache. Every scope comes from the newest verified state the
// gate holds of the client's network, so the exchange grants exactly what evs
// and gkm then honor (D-ACL-21), and proj_v is the position n of the state read.
//
//	repo:<id>:<role>   §8's rows through ACL's AclExchangeScopes, which owns the
//	                   deposit|r|rw|admin table, §10.6's audience split and the
//	                   directory's scopes; one refused scope refuses itself alone
//	repo:<config>:admin  from base 1 to each config writer, a member device
//	                   of an AdminSet member that is not read_only (QD-894):
//	                   it creates the config repo (§11.12), pushes its head
//	                   and forms its group (§10.6), and later re-forms the
//	                   group (§10.8), posts its ladder and activates the
//	                   repo. §7.9's bootstrap sidecar, the Genesis's
//	                   owner_sidecar_id, is the first of them, and holds it
//	                   only while it is one. ACL's table gives the same
//	                   sidecars the config's admin, so evs and gkm honor
//	                   what is granted here
//	recovery:<M>       to an unadmitted client of member M alone, at gkm, for M's
//	                   own recovery wraps (§7.9's Recovery before admission row):
//	                   its sidecar holds no row in the state, its client is no
//	                   tagged or ephemeral one, M is the member its credential
//	                   names and a member of the state
//	forward_only       a sidecar S's forwarding client F (§7.4, owner decision
//	                   197; TEAM-M8-02) acts as S at every gate (D-ACL-3), so it
//	                   gets repo:<config_repo_id>:r alone, at evs and gkm, and
//	                   only while S's forwarding Delegation is live (§7.9's
//	                   forwarding row), whatever S reads: no other repo scope, no
//	                   config admin, no recovery scope, nothing at another
//	                   audience. Only the newest active forwarding child of S's
//	                   current client speaks for S (model.ForwardingClientSidecar),
//	                   so a setup that supersedes S's Delegation with other keys
//	                   ends the old F's exchange; the token names S as its sidecar
//	feedback:<scope>   at the feedback audience alone, from its own table
//	                   (sidecar.AclFeedbackScopes; DESIGN-COMPUTE §28.10, §28.11;
//	                   grantFeedback), which also names the support thread's
//	                   member; refused whole to a forwarding client, a client
//	                   bound to no sidecar and a sidecar out of standing
//
// Re-seed mode (§7.8, §19.10; TEAM-M3-02): while sidecar.yml's reseed is true
// the exchange asks GrantReseed in place of Grant, which reads no projection,
// since a site loss took the log: it mints repo:<id>:admin, at evs and gkm and
// for any repo, to the sidecars the restored rows list under the network's
// Owners and Admins (model.ConfigReseedAdminSidecar), for evs's POST
// /evs/v1/repos/<id>/reseed, gkm's GroupForm and the config repo's head, which
// the device that resumes the log reads and may push before its base, and
// answers every other request restore_required: another scope, another audience, a forwarding
// client, any other sidecar. It holds for each network until its resume base
// lands, which sets the network's resumed marker in Redis {acl_<networkId>}r
// (model.ConfigReseedResumed; QD-724): from then the exchange asks Grant for
// that network again, while every network whose log has not resumed stays in
// re-seed mode until the operator turns reseed off.
//
// Community (§7.8's Community rows, D-TEAM-38; owner decision 816;
// storage-community-api): a network whose log is in a local store has no
// projection here, its stores authorizing each caller by its socket identity
// (§7.9's Local stores), so the exchange asks no source for it and takes
// exchangeCommunityGrant instead: sockets, dns, certs and mail tokens to any
// active sidecar client of the network, with no admission checked, no scope,
// no member and proj_v 0, the gates behind them checking only that both ends
// are the network's clients (§8.10). Support's token alone has scopes and a
// member there (exchangeCommunityFeedback; number 1552 of the release's
// record), since the support conversation lies with URnetwork on every plan.
// compute's token is issued as sockets' is (DESIGN-COMPUTE §14.2's Auth row,
// D-CACL-9): the broker applies its defaults to a Community caller, and until
// its Community rule reads one it finds no state for the network and answers
// 503, allowing nothing. evs and gkm are refused it outside a downgrade's grace
// (exchange.go). In a grace evs and gkm come from Grant as for any network, over
// api's last state, the tip at which api stopped writing.
//
// Refused whole: a client whose sidecar the state revoked, reaped, parked or
// suspended, whose not_after passed or whose member left (invalid_grant); an
// unadmitted client asking anything but its own recovery scope at gkm
// (invalid_grant); a request no scope of which is granted (invalid_scope); and
// the api's audience, which is never issued (invalid_target). A missing
// verified snapshot queues a load and makes the exchange temporarily unavailable.
//
// Nothing here reads a token or a proof; the exchange checked both. Safe for
// concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The exchange cannot judge the request now: the network's verified state is
// not loaded, so it is refused, retryable, rather than guessed.
var ErrExchangeUnavailable = errors.New("temporarily_unavailable")

// §8.9's gate cache as the exchange reads it: sidecar.AclGateCache's methods, or
// a test's stand-in.
type ExchangeGate interface {
	// The network's newest verified state and what the cache says of it, with
	// no I/O.
	State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus)
	// Tells the cache the exchange needs the network, which starts its load.
	Changed(networkId sidecar.Id)
}

// What the projection's source reads besides the gate.
type ExchangeScopeSettings struct {
	// The clock grants and admissions expire by. nil is real time.
	Clock sidecar.Clock
}

func DefaultExchangeScopeSettings() *ExchangeScopeSettings {
	return &ExchangeScopeSettings{}
}

// The source's reads of api's records, which tests replace.
var (
	// whether the client's owner row marks it tagged or ephemeral, no member's
	// device
	exchangeScopeClientTaggedOrEphemeral = func(ctx context.Context, clientId server.Id) (bool, error) {
		return model.ClientTaggedOrEphemeral(ctx, clientId)
	}
	// whether the client is a forwarding client or a child of one
	exchangeScopeClientForwardOnly = model.ClientForwardOnly
	// the sidecar a forwarding client speaks for, nil for one that speaks for
	// none
	exchangeScopeForwardingSidecar = model.ForwardingClientSidecar
	// whether the restored rows list the sidecar under its network's Owners
	// and Admins, and its member
	exchangeScopeReseedAdminSidecar = model.ConfigReseedAdminSidecar
	// whether the network's log resumed after a site loss, which ends its
	// re-seed mode
	exchangeReseedResumed = model.ConfigReseedResumed
	// the client's owner row, and the member that a user is in a network
	exchangeClientOwner   = model.GetClientOwner
	exchangeSponsorMember = urcliTokenMemberId
)

// The real ExchangeScopeSource over a gate.
type ProjectionExchangeScopeSource struct {
	gate     ExchangeGate
	settings *ExchangeScopeSettings
}

// The source over gate; nil settings are the defaults.
func NewProjectionExchangeScopeSource(gate ExchangeGate, settings *ExchangeScopeSettings) *ProjectionExchangeScopeSource {
	if settings == nil {
		settings = DefaultExchangeScopeSettings()
	}
	return &ProjectionExchangeScopeSource{gate: gate, settings: settings}
}

var _ ExchangeReseedScopeSource = (*ProjectionExchangeScopeSource)(nil)

func (self *ProjectionExchangeScopeSource) now() time.Time {
	if self.settings.Clock != nil {
		return self.settings.Clock.Now()
	}
	return server.NowUtc()
}

// The acl audience a service audience takes repo scopes as, 0 for the services
// that take none; false for an audience the exchange never issues.
func exchangeAclAudience(audience string) (sidecar.AclTokenAudience, bool) {
	switch audience {
	case "evs":
		return sidecar.AclTokenAudienceEvs, true
	case "gkm":
		return sidecar.AclTokenAudienceGkm, true
	}
	if IsServiceTokenAudience(audience) {
		return 0, true
	}
	return 0, false
}

// Whether a public name is served with the audience's tokens: its registration
// at sockets and its certificate at certs.
func exchangePublishAudience(audience string) bool {
	return audience == "sockets" || audience == "certs"
}

// Whether the audience is a hosted store's, evs's or gkm's, which a Community
// network's local stores stand in for outside a downgrade's grace.
func exchangeHostedAudience(audience string) bool {
	return audience == "evs" || audience == "gkm"
}

// The audiences §7.8's Community row issues with no admission, and compute's,
// issued as sockets' is (D-CACL-9).
var exchangeCommunityAudiences = map[string]bool{
	"sockets": true,
	"dns":     true,
	"certs":   true,
	"mail":    true,
	"compute": true,
}

// The grant for a client of a network whose log is in a local store, outside
// evs and gkm (see the file header): no scope, no member and proj_v 0, to a
// client bound to a sidecar that is no forwarding client, whatever any log
// says of it. The exchange checked the client active and its proof before.
func exchangeCommunityGrant(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: no request", ErrInvalidRequest)
	}
	if request.Audience == exchangeFeedbackAudience {
		return exchangeCommunityFeedback(ctx, request)
	}
	if !exchangeCommunityAudiences[request.Audience] {
		return nil, fmt.Errorf("%w: a Community network's exchange issues sockets, dns, certs, mail, compute and support's alone", ErrInvalidTarget)
	}
	if 0 < len(request.Scopes) {
		return nil, fmt.Errorf("%w: a Community network's tokens carry no scope", ErrInvalidScope)
	}
	forwardOnly, err := exchangeScopeClientForwardOnly(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's marks: %w", ErrExchangeUnavailable, err)
	}
	if forwardOnly {
		// as Grant's grantForwardOnly: the config's r at evs and gkm alone
		return nil, fmt.Errorf("%w: a forwarding client exchanges for the config's r at evs and gkm alone", ErrInvalidScope)
	}
	if request.SidecarId == nil {
		return nil, fmt.Errorf("%w: a client bound to no sidecar is no sidecar client", ErrInvalidGrant)
	}
	return &ExchangeScopeGrant{Scopes: []string{}}, nil
}

// Support's grant for a client of a network whose log is in a local store
// (DESIGN-COMPUTE §28.10): the feedback scopes of grantFeedback's table and no
// other, by who the client is in its owner row, since api holds no log that says
// it. A member's device sends, reports and reads in its member's thread; a
// tagged client, an agents' enclave among them, sends and reads its own in its
// sponsor's. Refused whole, as the table refuses them (invalid_grant): a
// forwarding client, a client bound to no sidecar, an ephemeral device, and one
// whose row names nobody. What only the log knows, read_only and paired, the
// device asks its own log (sidecar's support_token_own_log.go), and a device
// revoked there is a client removed here (§7.10), which the exchange refused.
func exchangeCommunityFeedback(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	forwardOnly, err := exchangeScopeClientForwardOnly(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's marks: %w", ErrExchangeUnavailable, err)
	}
	if forwardOnly || request.SidecarId == nil {
		return nil, fmt.Errorf("%w: a forwarding client or a client bound to no sidecar takes no feedback token", ErrInvalidGrant)
	}
	owner, err := exchangeClientOwner(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's owner: %w", ErrExchangeUnavailable, err)
	}
	var sender sidecar.AclFeedbackSender
	var memberId server.Id
	switch {
	case owner == nil:
		return nil, fmt.Errorf("%w: a client with no owner row", ErrInvalidGrant)
	case owner.Tagged && owner.SponsorUserId != nil:
		sender = sidecar.AclFeedbackSenderTagged
		if memberId, err = exchangeSponsorMember(ctx, request.NetworkId, *owner.SponsorUserId); err != nil {
			return nil, fmt.Errorf("%w: a tagged client with no sponsor: %w", ErrInvalidGrant, err)
		}
	case !owner.Tagged && !owner.Ephemeral && owner.MemberId != nil:
		sender, memberId = sidecar.AclFeedbackSenderDevice, *owner.MemberId
	default:
		return nil, fmt.Errorf("%w: no member's device and no sponsored client", ErrInvalidGrant)
	}
	feedbackGrant := sidecar.AclFeedbackSenderGrant(sender, sidecar.Id(memberId), request.Scopes)
	if len(feedbackGrant.Scopes) == 0 {
		return nil, fmt.Errorf("%w: none of the scopes is a feedback scope of this client's", ErrInvalidScope)
	}
	return &ExchangeScopeGrant{Scopes: feedbackGrant.Scopes, MemberId: &memberId}, nil
}

// One repo scope parsed, false for a scope that is not repo:<id>:<role>.
func parseExchangeRepoScope(scope string) (repoId sidecar.Id, role string, ok bool) {
	rest, ok := strings.CutPrefix(scope, ServiceTokenRepoScopePrefix)
	if !ok {
		return sidecar.Id{}, "", false
	}
	idText, role, ok := strings.Cut(rest, ":")
	if !ok {
		return sidecar.Id{}, "", false
	}
	repoId, err := sidecar.ParseId(idText)
	if err != nil || repoId == (sidecar.Id{}) {
		return sidecar.Id{}, "", false
	}
	return repoId, role, true
}

// A scope with the id it names in its one text, and every other scope as it is.
func canonicalExchangeScope(scope string) string {
	if repoId, role, ok := parseExchangeRepoScope(scope); ok {
		return ServiceTokenRepoScopePrefix + repoId.String() + ":" + role
	}
	if memberId, ok := parseExchangeRecoveryScope(scope); ok {
		return ServiceTokenRecoveryScopePrefix + memberId.String()
	}
	return scope
}

// The member a recovery scope names, false for a scope that is not
// recovery:<member_id>.
func parseExchangeRecoveryScope(scope string) (sidecar.Id, bool) {
	idText, ok := strings.CutPrefix(scope, ServiceTokenRecoveryScopePrefix)
	if !ok {
		return sidecar.Id{}, false
	}
	memberId, err := sidecar.ParseId(idText)
	if err != nil || memberId == (sidecar.Id{}) {
		return sidecar.Id{}, false
	}
	return memberId, true
}

// The network's newest verified state, or ErrExchangeUnavailable while the gate
// holds none.
func (self *ProjectionExchangeScopeSource) snapshot(networkId server.Id) (*sidecar.AclGateSnapshot, error) {
	return verifiedGateSnapshot(self.gate, networkId)
}

func verifiedGateSnapshot(gate ExchangeGate, networkId server.Id) (*sidecar.AclGateSnapshot, error) {
	if gate == nil {
		return nil, fmt.Errorf("%w: no gate", ErrExchangeUnavailable)
	}
	snapshot := sidecar.RequestAclGateSnapshot(gate, sidecar.Id(networkId))
	if snapshot == nil || snapshot.Config == nil || snapshot.Acl == nil {
		return nil, fmt.Errorf("%w: the network's state is not loaded", ErrExchangeUnavailable)
	}
	return snapshot, nil
}

// Whether the state lets the admitted sidecar take any token at now: not
// revoked or reaped, its member still a member, not parked or suspended, its
// not_after unpassed (§8.6's hard denies). A row the state does not hold is no
// admission.
func exchangeSidecarStanding(state *sidecar.ConfigState, acl *sidecar.AclState, sidecarId sidecar.Id, now time.Time) bool {
	row := state.SidecarRow(sidecarId)
	if row == nil || !acl.Admitted(sidecarId) || state.Parked(sidecarId) || state.Suspended(sidecarId) {
		return false
	}
	return row.GetNotAfter() == 0 || now.UnixMilli() < row.GetNotAfter()
}

// The member an admitted sidecar's row names, nil for a tagged sidecar.
func exchangeSidecarMember(state *sidecar.ConfigState, sidecarId sidecar.Id) *server.Id {
	admitted := state.Sidecar(sidecarId)
	if admitted == nil || admitted.MemberId == (sidecar.Id{}) || 0 < len(admitted.TagIds) {
		return nil
	}
	memberId := server.Id(admitted.MemberId)
	return &memberId
}

// The feedback service's audience (DESIGN-COMPUTE §28.10; SUP-M13-08): its
// scopes and its thread member come from its own table, never the repo table's.
const exchangeFeedbackAudience = "feedback"

// The grant at the feedback audience (sidecar.AclFeedbackScopes; §28.10,
// §28.11): a member's device and an agents' enclave send, report and read in the
// member's thread, a tagged sidecar sends and reads its own in its sponsor's, and
// the indexer enclave reports alone in no thread. A forwarding client, a client
// bound to no sidecar and a sidecar the table refuses get no token
// (invalid_grant); a request the table grants none of is invalid_scope. A
// Community network's comes from exchangeCommunityFeedback.
func grantFeedback(snapshot *sidecar.AclGateSnapshot, request *ExchangeScopeRequest, forwardOnly bool, now time.Time) (*ExchangeScopeGrant, error) {
	sidecarId := sidecar.Id{}
	if request.SidecarId != nil {
		sidecarId = sidecar.Id(*request.SidecarId)
	}
	feedbackGrant, err := sidecar.AclFeedbackScopes(snapshot.Config, &sidecar.AclExchangeRequest{
		SidecarId:   sidecarId,
		Audience:    sidecar.AclTokenAudienceFeedback,
		Scopes:      request.Scopes,
		ForwardOnly: forwardOnly,
		Now:         now,
	})
	if err != nil {
		if errors.Is(err, sidecar.ErrAclFeedbackRefused) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
		}
		return nil, err
	}
	if len(feedbackGrant.Scopes) == 0 {
		return nil, fmt.Errorf("%w: the projection grants none of the feedback scopes", ErrInvalidScope)
	}
	grant := &ExchangeScopeGrant{
		Scopes:      feedbackGrant.Scopes,
		ProjVersion: feedbackGrant.ProjVersion,
	}
	if feedbackGrant.MemberId != (sidecar.Id{}) {
		memberId := server.Id(feedbackGrant.MemberId)
		grant.MemberId = &memberId
	}
	return grant, nil
}

// The scopes for the request, from the newest verified state of its network.
func (self *ProjectionExchangeScopeSource) Grant(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: no request", ErrInvalidRequest)
	}
	aclAudience, ok := exchangeAclAudience(request.Audience)
	if !ok {
		return nil, fmt.Errorf("%w: the audience is never issued", ErrInvalidTarget)
	}
	snapshot, err := self.snapshot(request.NetworkId)
	if err != nil {
		return nil, err
	}
	state := snapshot.Config
	now := self.now()

	forwardOnly, err := exchangeScopeClientForwardOnly(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's marks: %w", ErrExchangeUnavailable, err)
	}
	if request.Audience == exchangeFeedbackAudience {
		return grantFeedback(snapshot, request, forwardOnly, now)
	}
	if forwardOnly {
		return self.grantForwardOnly(ctx, snapshot, request, aclAudience, now)
	}

	if request.SidecarId == nil || state.SidecarRow(sidecar.Id(*request.SidecarId)) == nil {
		return self.grantUnadmitted(ctx, snapshot, request)
	}
	sidecarId := sidecar.Id(*request.SidecarId)
	// An agents' incarnation can request only evs and gkm scopes, on its verified vault and the config's r, and dns,
	// whose zone read answers any admitted sidecar (§12.8): with no zone it knows no private name, so its exits, which
	// must refuse those, open nothing (DESIGN-COMPUTE §11.8). The table below checks each scope and the tagged subject
	// carries no member identity. While it stands it also requests compute, whose broker answers it its own row alone,
	// by which it learns of its stop and signs its own revocation (DESIGN-COMPUTE §11.11, QD-1808). While a publish grant
	// of its own stands it may also ask the sockets' and the certificates' services, which hold it to that name.
	if !exchangeSidecarStanding(state, snapshot.Acl, sidecarId, now) &&
		!((aclAudience != 0 || request.Audience == "dns") && snapshot.Acl.HoldsSponsorVault(sidecarId, now)) &&
		!(request.Audience == "compute" && snapshot.Acl.AgentsEnclaveStanding(sidecarId, now.UnixMilli())) &&
		!(exchangePublishAudience(request.Audience) && snapshot.Acl.EnclavePublishes(sidecarId, now)) {
		return nil, fmt.Errorf("%w: the client's sidecar is not admitted", ErrInvalidGrant)
	}

	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		return nil, fmt.Errorf("the state's genesis names no config repo: %w", err)
	}
	// the config's admin goes to each config writer, from base 1 (QD-894); §7.9's
	// bootstrap sidecar is the first of them. The table judges it too, so no
	// scope is granted here that a gate would not honor
	configAdmin := aclAudience != 0 && state.Base() != nil && state.IsConfigWriter(sidecarId)

	tableScopes := []string{}
	for _, scope := range request.Scopes {
		repoId, role, ok := parseExchangeRepoScope(scope)
		if ok && repoId == configRepoId && role == "admin" && !configAdmin {
			continue
		}
		if ok {
			tableScopes = append(tableScopes, scope)
		}
	}
	tableGranted := map[string]bool{}
	if 0 < len(tableScopes) && aclAudience != 0 {
		tableGrant, err := sidecar.AclExchangeScopes(state, &sidecar.AclExchangeRequest{
			SidecarId: sidecarId,
			Audience:  aclAudience,
			Scopes:    tableScopes,
			Now:       now,
		})
		if err != nil {
			if errors.Is(err, sidecar.ErrAclExchangeScope) {
				return nil, fmt.Errorf("%w: %w", ErrInvalidScope, err)
			}
			return nil, err
		}
		for _, scope := range tableGrant.Scopes {
			tableGranted[scope] = true
		}
	}

	grant := &ExchangeScopeGrant{
		Scopes:      []string{},
		ProjVersion: snapshot.Pin.GetVersion(),
		MemberId:    exchangeSidecarMember(state, sidecarId),
	}
	for _, scope := range request.Scopes {
		if tableGranted[scope] {
			grant.Scopes = append(grant.Scopes, scope)
		}
	}
	if 0 < len(request.Scopes) && len(grant.Scopes) == 0 {
		return nil, fmt.Errorf("%w: the projection grants none of the scopes", ErrInvalidScope)
	}
	return grant, nil
}

// An unadmitted client's grant: only its own member's recovery scope at gkm, or
// a refusal.
func (self *ProjectionExchangeScopeSource) grantUnadmitted(ctx context.Context, snapshot *sidecar.AclGateSnapshot, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	refused := fmt.Errorf("%w: an unadmitted client gets only its own recovery scope at gkm", ErrInvalidGrant)
	if request.Audience != "gkm" || request.MemberId == nil {
		return nil, refused
	}
	memberId := sidecar.Id(*request.MemberId)
	asked := false
	for _, scope := range request.Scopes {
		if scopeMemberId, ok := parseExchangeRecoveryScope(scope); ok && scopeMemberId == memberId {
			asked = true
		}
	}
	if !asked || snapshot.Config.Member(memberId) == nil {
		return nil, refused
	}
	taggedOrEphemeral, err := exchangeScopeClientTaggedOrEphemeral(ctx, request.SubjectClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's owner row: %w", ErrExchangeUnavailable, err)
	}
	if taggedOrEphemeral {
		return nil, refused
	}
	grant := &ExchangeScopeGrant{
		Scopes:      []string{},
		ProjVersion: snapshot.Pin.GetVersion(),
		MemberId:    request.MemberId,
	}
	for _, scope := range request.Scopes {
		if scopeMemberId, ok := parseExchangeRecoveryScope(scope); ok && scopeMemberId == memberId {
			grant.Scopes = append(grant.Scopes, scope)
		}
	}
	return grant, nil
}

// A forwarding client's grant: the config's r at evs or gkm while its sidecar's
// forwarding Delegation is live, or a refusal.
func (self *ProjectionExchangeScopeSource) grantForwardOnly(ctx context.Context, snapshot *sidecar.AclGateSnapshot, request *ExchangeScopeRequest, aclAudience sidecar.AclTokenAudience, now time.Time) (*ExchangeScopeGrant, error) {
	if aclAudience == 0 {
		return nil, fmt.Errorf("%w: a forwarding client exchanges for the config's r at evs and gkm alone", ErrInvalidScope)
	}
	forwardSidecarId, err := exchangeScopeForwardingSidecar(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the forwarding client's sidecar: %w", ErrExchangeUnavailable, err)
	}
	if forwardSidecarId == nil {
		return nil, fmt.Errorf("%w: the client speaks for no sidecar", ErrInvalidGrant)
	}
	state := snapshot.Config
	sidecarId := sidecar.Id(*forwardSidecarId)
	if !exchangeSidecarStanding(state, snapshot.Acl, sidecarId, now) {
		return nil, fmt.Errorf("%w: the forwarding client's sidecar is not admitted", ErrInvalidGrant)
	}
	tableGrant, err := sidecar.AclExchangeScopes(state, &sidecar.AclExchangeRequest{
		SidecarId:   sidecarId,
		Audience:    aclAudience,
		Scopes:      request.Scopes,
		ForwardOnly: true,
		Now:         now,
	})
	if err != nil {
		if errors.Is(err, sidecar.ErrAclExchangeScope) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidScope, err)
		}
		return nil, err
	}
	if len(tableGrant.Scopes) == 0 {
		return nil, fmt.Errorf("%w: a forwarding client gets the config's r alone, while its sidecar's forwarding Delegation is live", ErrInvalidScope)
	}
	return &ExchangeScopeGrant{
		Scopes:      tableGrant.Scopes,
		ProjVersion: snapshot.Pin.GetVersion(),
		MemberId:    exchangeSidecarMember(state, sidecarId),
		SidecarId:   forwardSidecarId,
	}, nil
}

// Re-seed mode's grant (see the file header): repo:<id>:admin alone, at evs and
// gkm, to an Owner's or Admin's sidecar as the restored rows list them, or
// restore_required.
func (self *ProjectionExchangeScopeSource) GrantReseed(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	restoreRequired := fmt.Errorf("%w: a restore holds the exchange but for its admins' re-seeds", ErrRestoreRequired)
	if request == nil || request.SidecarId == nil || 0 == len(request.Scopes) {
		return nil, restoreRequired
	}
	if aclAudience, ok := exchangeAclAudience(request.Audience); !ok || aclAudience == 0 {
		return nil, restoreRequired
	}
	for _, scope := range request.Scopes {
		if _, role, ok := parseExchangeRepoScope(scope); !ok || role != "admin" {
			return nil, restoreRequired
		}
	}
	forwardOnly, err := exchangeScopeClientForwardOnly(ctx, request.NetworkId, request.ClientId)
	if err != nil {
		return nil, fmt.Errorf("%w: the client's marks: %w", ErrExchangeUnavailable, err)
	}
	if forwardOnly {
		return nil, restoreRequired
	}
	memberId, admin, err := exchangeScopeReseedAdminSidecar(ctx, request.NetworkId, *request.SidecarId)
	if err != nil {
		return nil, fmt.Errorf("%w: the restored rows: %w", ErrExchangeUnavailable, err)
	}
	if !admin {
		return nil, restoreRequired
	}
	return &ExchangeScopeGrant{
		Scopes:   slices.Clone(request.Scopes),
		MemberId: memberId,
	}, nil
}
