package model

import (
	"context"
	"fmt"
	"slices"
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

// What a network may publish at once: its plan's tls_endpoints, and its standing's cap beside it. The plan counts pages
// and programs alone, by published (host, port). A host on the person's own domain is one more address of a page that
// has its unit already, so it takes a DNS entry of the plan and no endpoint (owner decision 1509), on every plan alike.
// The standing's cap is no plan's: in a network's first days, and while it is restricted, each own host counts toward
// it too, since one more address of a page is one more place for a page nobody has reviewed.
type tlsEndpointsRoom struct {
	// The limit that is reached first, -1 for none.
	Limit int64
	// The network's own hosts, where the standing's cap is that limit, else 0.
	CustomHostCount int64
	// Whether it is the standing's cap, which no plan lifts.
	StandingBinds bool
}

// The endpoints the network may have published, -1 for no limit.
func (self *tlsEndpointsRoom) Remaining() int64 {
	if self.Limit < 0 {
		return self.Limit
	}
	return max(0, self.Limit-self.CustomHostCount)
}

func newTlsEndpointsRoom(tierLimit int64, standing int64, customHostCount int64) *tlsEndpointsRoom {
	plan := &tlsEndpointsRoom{Limit: tierLimit}
	if standing < 0 {
		return plan
	}
	capped := &tlsEndpointsRoom{Limit: standing, CustomHostCount: customHostCount, StandingBinds: true}
	if 0 <= tierLimit && tierLimit < capped.Remaining() {
		return plan
	}
	return capped
}

// The network's room, tierLimit its tier's and rows' (-1 for none). A standing that does not read is an error.
func networkTlsEndpointsRoom(ctx context.Context, networkId server.Id, tierLimit int64) (*tlsEndpointsRoom, error) {
	standing, _, err := networkTlsEndpointsLimit(ctx, networkId, proSidecarLimitNone)
	if err != nil {
		return nil, err
	}
	customHostCount := int64(0)
	if 0 <= standing {
		customHostCount = dnsCustomHostCount(ctx, networkId)
	}
	return newTlsEndpointsRoom(tierLimit, standing, customHostCount), nil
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
	tier, limits := networkSidecarLimitsWithTier(ctx, nil, networkId)
	// a standing guards against abuse, so one that does not read refuses, and the writer asks again
	room, err := networkTlsEndpointsRoom(ctx, networkId, limits.Limit(sidecar.AclTlsEndpointsLimitKey))
	if err != nil {
		return fmt.Errorf("the network's standing: %w", err)
	}
	refusal := sidecar.AclCheckTlsEndpoints(acl, ask, timeMs, room.Remaining(), !room.StandingBinds)
	if refusal == nil {
		return nil
	}
	// refusal counts the pages and programs alone, and the room's own hosts come beside them
	named := tlsEndpointsRefusal(ctx, networkId, tier, room)
	named.Used += refusal.Used
	if !room.StandingBinds {
		named.Upgrade = quotaRefusalUpgrade(tier, sidecar.AclTlsEndpointsLimitKey, named.Used, networkSidecarLimitHasRow(ctx, nil, networkId, sidecar.AclTlsEndpointsLimitKey))
	}
	return NewQuotaRefusalError(named)
}

// What a new page or program of a network on tier past room is refused with, whose Used is the network's own hosts where
// they count: whoever refuses adds the pages and programs published. The first days' cap names the day it ends and no
// bigger plan, a plan's limit the plan.
func tlsEndpointsRefusal(ctx context.Context, networkId server.Id, tier NetworkTier, room *tlsEndpointsRoom) *sidecar.QuotaRefusal {
	refusal := &sidecar.QuotaRefusal{LimitKey: sidecar.AclTlsEndpointsLimitKey, Limit: room.Limit, Used: room.CustomHostCount}
	if room.StandingBinds {
		refusal.UntilMs = quotaRefusalUntilMs(NetworkFirstDaysEndTime(ctx, networkId))
	} else {
		refusal.Upgrade = quotaRefusalUpgrade(tier, sidecar.AclTlsEndpointsLimitKey, room.Limit, networkSidecarLimitHasRow(ctx, nil, networkId, sidecar.AclTlsEndpointsLimitKey))
	}
	return refusal
}

// The sequencer's AdmissionCap: config_admissions, then the grant activation limits.
func CheckConfigAppendLimits(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signedBytes []byte, verdict sidecar.ConfigVerdict, timeMs int64) error {
	if err := CheckConfigAdmissionCap(ctx, networkId, state, signedBytes, verdict, timeMs); err != nil {
		return err
	}
	return CheckGrantActivationLimits(ctx, networkId, state, signedBytes, verdict, timeMs)
}
