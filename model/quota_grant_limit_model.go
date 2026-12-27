package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// §20.7's tls_endpoints row at api's verifier (QUOTA-M4-04): publish grants per (host, port), counted at grant
// activation. Readers evaluate no tier, so the count sits outside the shared fold: the writer checks its
// QuotaLimits with sidecar.AclCheckGrantActivateQuota, and api checks NetworkSidecarLimits here, through the
// sequencer's AdmissionCap hook beside config_admissions (config_log_redis.go), on the one table
// sidecar.AclCheckTlsEndpoints keeps. A refusal is the QuotaRefusal itself, answered as §7.9's refused
// statement. Dark while enforce_sidecar_limits is off, and it judges only the activation, so a grant that is
// active keeps running through a downgrade until it expires.
//
// §21.7's standing caps the count whatever the tier (CONTRACTS.md C-20; QUOTA-M5-01): a network on probation,
// under 7 days old, or restricted holds at most one endpoint, so a Pro network's first week holds one. The
// standing is ABUSE's to read (model.AbuseStandingLimits, ABUSE-M5-07), which installs its read here with
// SetTlsEndpointStandingLimit. Until it does, every network is judged as on probation, the closed direction, and
// a read that fails refuses the activation. A refusal the standing makes says no purchase lifts it: time lifts
// probation, and review a restriction. The writer does not know the standing, so on probation its second
// endpoint is refused here rather than before it signs.

// The most endpoints the network's §21.7 standing allows, -1 for no cap beyond its tier's. Safe for concurrent use.
type TlsEndpointStandingLimit func(ctx context.Context, networkId server.Id) (limit int64, err error)

type GrantActivationLimitSettings struct {
	// The endpoints a network may hold while no standing read is installed: §21.7 probation's one, the most a
	// network whose standing is unknown may be allowed.
	UnreadStandingTlsEndpoints int64
}

func DefaultGrantActivationLimitSettings() *GrantActivationLimitSettings {
	return &GrantActivationLimitSettings{
		UnreadStandingTlsEndpoints: 1,
	}
}

var grantActivationLimitSettings = DefaultGrantActivationLimitSettings()

var tlsEndpointStandingLimitLock sync.Mutex
var tlsEndpointStandingLimit TlsEndpointStandingLimit

// Installs the standing read the tls_endpoints count takes, which ABUSE supplies from model.AbuseStandingLimits.
// nil removes it, and every network is then judged as on probation.
func SetTlsEndpointStandingLimit(standingLimit TlsEndpointStandingLimit) {
	tlsEndpointStandingLimitLock.Lock()
	defer tlsEndpointStandingLimitLock.Unlock()
	tlsEndpointStandingLimit = standingLimit
}

// Installs a standing read for a test and returns what restores the one before.
func Testing_SetTlsEndpointStandingLimit(standingLimit TlsEndpointStandingLimit) func() {
	tlsEndpointStandingLimitLock.Lock()
	defer tlsEndpointStandingLimitLock.Unlock()
	previous := tlsEndpointStandingLimit
	tlsEndpointStandingLimit = standingLimit
	return func() {
		SetTlsEndpointStandingLimit(previous)
	}
}

// The network's tls_endpoints: the lower of tierLimit, its tier's and rows' (-1 for none), and what its standing
// allows, and whether the standing's cap is the one that holds, which it does where the two are equal.
func networkTlsEndpointsLimit(ctx context.Context, networkId server.Id, tierLimit int64) (limit int64, standingBinds bool, returnErr error) {
	tlsEndpointStandingLimitLock.Lock()
	standingLimit := tlsEndpointStandingLimit
	tlsEndpointStandingLimitLock.Unlock()
	standing := grantActivationLimitSettings.UnreadStandingTlsEndpoints
	if standingLimit != nil {
		var err error
		standing, err = standingLimit(ctx, networkId)
		if err != nil {
			return 0, false, err
		}
	}
	if 0 <= standing && (tierLimit < 0 || standing <= tierLimit) {
		return standing, true, nil
	}
	return tierLimit, false, nil
}

// The own hosts of a network as its standing's cap counts them. The plan counts pages and programs alone, by published
// (host, port): a host on the person's own domain is one more address of a page that has its unit already, so it takes
// a DNS entry of the plan and no endpoint (owner decision 1509), on every plan alike. The standing's cap is no plan's:
// in a network's first days, and while it is restricted, one more address is one more place for a page nobody has
// reviewed. There a host is one with the page of the same network that it leads to, and everything past that pair
// takes a unit of its own: a second page, a second host of one page, and a host whose page isn't published (owner
// decision 1544).
type tlsOwnHosts struct {
	// The names that they lead to, tls/443/<owner>, each once and sorted: one unit each, published or not.
	names []string
	// The hosts after each name's first, one unit each.
	extraCount int64
}

// The endpoint that a host of the network's own domains leads to: a visitor opens its page on the web's port.
func tlsOwnHostName(ownerLabel string) string {
	return "tls/443/" + ownerLabel
}

// Pending and withheld hosts keep their rows and count until they are removed. owners is each host's owner, a name in
// the network's own zone.
func newTlsOwnHosts(owners []string) *tlsOwnHosts {
	hosts := &tlsOwnHosts{}
	for _, owner := range owners {
		label, _, _ := strings.Cut(owner, ".")
		hosts = hosts.with(label)
	}
	return hosts
}

// The hosts with one more, which leads to that label of the network's zone.
func (self *tlsOwnHosts) with(ownerLabel string) *tlsOwnHosts {
	name := tlsOwnHostName(ownerLabel)
	if slices.Contains(self.names, name) {
		return &tlsOwnHosts{names: self.names, extraCount: self.extraCount + 1}
	}
	names := append(slices.Clone(self.names), name)
	slices.Sort(names)
	return &tlsOwnHosts{names: names, extraCount: self.extraCount}
}

// The units that the network's own hosts and published names take together.
func (self *tlsOwnHosts) unitCount(publishedNames map[string]bool) int64 {
	count := int64(len(publishedNames)) + self.extraCount
	for _, name := range self.names {
		if !publishedNames[name] {
			count += 1
		}
	}
	return count
}

// The refusal of what ask publishes at acl past standing, nil for none.
func (self *tlsOwnHosts) checkStanding(acl *sidecar.AclState, ask *sidecar.AclGrantAsk, timeMs int64, standing int64) *sidecar.QuotaRefusal {
	refusal := sidecar.AclCheckTlsEndpoints(acl, ask, timeMs, max(0, standing-self.extraCount), false, self.names...)
	if refusal != nil {
		refusal.Limit, refusal.Used = standing, refusal.Used+self.extraCount
	}
	return refusal
}

// What a network that keeps its own log may have live, tierLimit its tier's and rows' (-1 for none): the count of names,
// -1 for no limit, the names among them that its own hosts hold, and what a new name past the count is refused with, nil
// for no limit (socketsservice.TlsListenFacts). A standing that does not read is an error.
func networkTlsListenEndpoints(ctx context.Context, networkId server.Id, tierLimit int64) (limit int64, hostNames []string, refusal *tlsListenRefusal, returnErr error) {
	standing, _, err := networkTlsEndpointsLimit(ctx, networkId, proSidecarLimitNone)
	if err != nil {
		return 0, nil, nil, err
	}
	if standing < 0 {
		return tierLimit, nil, newTlsListenRefusal(tierLimit, standing, 0), nil
	}
	hosts := networkTlsOwnHosts(ctx, networkId)
	limit, hostNames = tlsListenEndpoints(tierLimit, standing, hosts)
	return limit, hostNames, newTlsListenRefusal(tierLimit, standing, hosts.extraCount), nil
}

// The limit that a network's live names reach first, as its person reads it.
type tlsListenRefusal struct {
	limit int64
	// What counts toward it beside the live names and the own hosts' names: the hosts after each name's first, under
	// the standing's cap alone.
	usedCount int64
	// Whether it is the standing's cap, which no plan lifts. It is where the two are equal.
	standingBinds bool
}

func newTlsListenRefusal(tierLimit int64, standing int64, extraCount int64) *tlsListenRefusal {
	if 0 <= standing && (tierLimit < 0 || standing-extraCount <= tierLimit) {
		return &tlsListenRefusal{limit: standing, usedCount: extraCount, standingBinds: true}
	}
	if tierLimit < 0 {
		return nil
	}
	return &tlsListenRefusal{limit: tierLimit}
}

// What a network on tier is told, whose Used the socket service completes with the names it counts. The first days' cap
// names the day it ends and no bigger plan, a plan's limit the plan.
func (self *tlsListenRefusal) quotaRefusal(ctx context.Context, networkId server.Id, tier NetworkTier) *sidecar.QuotaRefusal {
	refusal := &sidecar.QuotaRefusal{LimitKey: sidecar.AclTlsEndpointsLimitKey, Limit: self.limit, Used: self.usedCount}
	if self.standingBinds {
		refusal.UntilMs = quotaRefusalUntilMs(NetworkFirstDaysEndTime(ctx, networkId))
	} else {
		refusal.Upgrade = quotaRefusalUpgrade(tier, sidecar.AclTlsEndpointsLimitKey, self.limit, networkSidecarLimitHasRow(ctx, nil, networkId, sidecar.AclTlsEndpointsLimitKey))
	}
	return refusal
}

// One number holds both limits: the plan's alone where the cap can't be reached first, else the lower of the two.
func tlsListenEndpoints(tierLimit int64, standing int64, hosts *tlsOwnHosts) (limit int64, hostNames []string) {
	capped := max(0, standing-hosts.extraCount)
	if 0 <= tierLimit && tierLimit+int64(len(hosts.names)) <= capped {
		return tierLimit, nil
	}
	if 0 <= tierLimit {
		capped = min(capped, tierLimit)
	}
	return capped, hosts.names
}

// The sequencer's grant activation limits: a GrantActivate that passed at state, the tip api appends at,
// sequenced at timeMs, is refused past the network's tls_endpoints, after its standing, with a
// *QuotaRefusalError. Anything else passes.
func CheckGrantActivationLimits(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signedBytes []byte, verdict sidecar.ConfigVerdict, timeMs int64) error {
	if !Pro().EnforceSidecarLimits || !verdict.Accepted() || verdict.SignedType != bridge.SignedType_SIGNED_GRANT_ACTIVATE {
		return nil
	}
	signed := &bridge.Signed{}
	activate := &protocol.GrantActivate{}
	if err := proto.Unmarshal(signedBytes, signed); err != nil {
		return fmt.Errorf("a GrantActivate that is no Signed: %w", err)
	}
	if err := proto.Unmarshal(signed.GetBody(), activate); err != nil {
		return fmt.Errorf("a GrantActivate's body: %w", err)
	}
	ask, err := sidecar.AclGrantActivateAsk(activate)
	if err != nil {
		return err
	}
	if !slices.Contains(ask.Allow, protocol.AclAction_ACL_ACTION_PUBLISH) {
		// publishes nothing, so it takes no endpoint, and its standing is not read
		return nil
	}
	acl, err := state.Acl()
	if err != nil {
		return err
	}
	// a standing guards against abuse, so one that does not read refuses, and the writer asks again
	standing, _, err := networkTlsEndpointsLimit(ctx, networkId, proSidecarLimitNone)
	if err != nil {
		return fmt.Errorf("the network's standing: %w", err)
	}
	if 0 <= standing {
		// first, since no plan lifts it
		if refusal := networkTlsOwnHosts(ctx, networkId).checkStanding(acl, ask, timeMs, standing); refusal != nil {
			refusal.UntilMs = quotaRefusalUntilMs(NetworkFirstDaysEndTime(ctx, networkId))
			return NewQuotaRefusalError(refusal)
		}
	}
	tier, limits := networkSidecarLimitsWithTier(ctx, nil, networkId)
	refusal := sidecar.AclCheckTlsEndpoints(acl, ask, timeMs, limits.Limit(sidecar.AclTlsEndpointsLimitKey), true)
	if refusal == nil {
		return nil
	}
	refusal.Upgrade = quotaRefusalUpgrade(tier, sidecar.AclTlsEndpointsLimitKey, refusal.Used, networkSidecarLimitHasRow(ctx, nil, networkId, sidecar.AclTlsEndpointsLimitKey))
	return NewQuotaRefusalError(refusal)
}

// The sequencer's AdmissionCap: config_admissions, then the grant activation limits.
func CheckConfigAppendLimits(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signedBytes []byte, verdict sidecar.ConfigVerdict, timeMs int64) error {
	if err := CheckConfigAdmissionCap(ctx, networkId, state, signedBytes, verdict, timeMs); err != nil {
		return err
	}
	return CheckGrantActivationLimits(ctx, networkId, state, signedBytes, verdict, timeMs)
}
