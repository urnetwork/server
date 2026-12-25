package model

// Whether api holds a network's authorization log or a local store does (DESIGN.md §7.9's upgrade, downgrade and
// handoff rows; D-TEAM-36; D-TEAM-38; D-EVS-80; owner decision 816; storage-log-adopt-server). A Community network
// keeps its log in its own storage service, so api appends nothing to it: the log's POSTs answer 409 local_store from
// NetworkDowngradeTime on, and a read answers api's copy only through a downgrade's grace, while network_acl_head
// stands.
//
// A paid network's log is local too, while one of these holds:
//
//	Pro       it has no compute plan and is no Team, so its store is its own devices' (network_storage_plan_model.go):
//	          the owner's decision of 2026-12-22 gives it Community's rules, a first device enrolled on Pro included.
//	          api holds no entry 0 of it and takes none, base 1 or an adoption
//	moved     it is such a Pro network, and api stopped the log it holds for the store that takes it over (POST
//	          /network/config/release, config_log_handback.go; QD-1933), or a payment inside a grace, or after its end,
//	          found that log (recordConfigLogHandbackInTx), or a paid window opened inside a grace with no write, which
//	          the first check of an append then ends as a payment does (readConfigLogHandback): its rules are a
//	          downgrade's grace's, api serving its copy while it keeps it
//	upgrade   api holds no entry 0 of it, its plan hosts its store now, and one of its sidecars enrolled while its store was its own devices':
//	          its log stays theirs until the upgrade's first migration adopts it (POST /network/config/adopt,
//	          config_log_adopt.go), which brings entry 0 with it (question storage-plan-upgrade-before-adoption,
//	          QD-1578), so api takes no base 1 for it meanwhile
//
// A compute plan's or a Team's network whose devices enrolled there has api's log from base 1, and one whose log api
// holds, a Pro network's not yet moved off the hosted store (QD-1933) included, keeps every check on it. No client says
// which holds: the tier, compute_tier, the balances, the renewals, the enrollments and the hand-back are api's own rows.
//
// Every read NetworkLogLocal makes is fresh: the tier from the source of truth (NetworkTierOfFresh), entry 0 from the
// store and the head from Postgres, since an answer here decides whether an append is taken. networkLogLocalOf reads
// the head's row for entry 0, for the readers that hold no log store and decide no append.
//
// The rule is sidecar.yml's community_local switch (§19.11), off by default: until the operator turns it on, once the
// Community storage service is released on devices, a free network's log stays api's. Every process that judges a
// network by it reads it here, so api, taskworker, the compute block and the edges' blocks agree within one reread.
//
// A process that has not read the file once (server.SidecarConfig.FailedFirstRead) does not know the rule. No answer
// is then guessed: a check whose answer depends on it says unavailable, and api takes no log entry on a guess.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/urnetwork/server"
)

// The refusal's code: the network's log is held by a local store.
const ConfigLogCodeLocalStore = "local_store"

type NetworkLogLocalSettings struct {
	// Whether Community's rules hold at api: a free network's log is local, and so is that of a Pro network whose store
	// is its own devices', and of an upgraded one until its adoption.
	// Off, every network's log is api's, as before owner decision 816.
	CommunityLocal bool
	// This process has not read the switch once, so CommunityLocal, false, says nothing.
	Unknown bool
}

func DefaultNetworkLogLocalSettings() *NetworkLogLocalSettings {
	return &NetworkLogLocalSettings{
		CommunityLocal: false,
	}
}

// The settings one read of sidecar.yml gives.
func NetworkLogLocalSettingsOf(config *server.SidecarConfig) *NetworkLogLocalSettings {
	settings := DefaultNetworkLogLocalSettings()
	settings.CommunityLocal = config.CommunityLocal()
	settings.Unknown = config.FailedFirstRead()
	return settings
}

// Stands in for sidecar.yml's switch while a test sets it, nil otherwise.
var testingNetworkLogLocalSettings atomic.Pointer[NetworkLogLocalSettings]

// The rule as the newest read of sidecar.yml has it.
func GetNetworkLogLocalSettings() *NetworkLogLocalSettings {
	if settings := testingNetworkLogLocalSettings.Load(); settings != nil {
		return settings
	}
	return NetworkLogLocalSettingsOf(server.CurrentSidecarConfig())
}

// Stands in for sidecar.yml's switch, returning a restore function. For tests.
func Testing_SetNetworkLogLocalSettings(settings *NetworkLogLocalSettings) func() {
	previous := testingNetworkLogLocalSettings.Swap(settings)
	return func() {
		testingNetworkLogLocalSettings.Store(previous)
	}
}

// The process does not know yet whether Community's local rules hold (NetworkLogLocalSettings.Unknown).
var ErrNetworkLogLocalUnknown = errors.New("sidecar.yml has not been read, so where a Community network's log is held is not known")

// 409 local_store: the network's log is held by a local store.
func NewConfigLogLocalStoreError(text string) *ConfigLogError {
	return &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeLocalStore, Err: errors.New(text)}
}

// Whether the network's log is local, and whether api still serves its copy through a downgrade's grace: local when
// the tier is free, or api holds no entry 0 and the network is on Pro with a store of its own devices', or has a sidecar
// that enrolled while its store was, or api stopped the log it holds for that Pro network's own store; in grace when
// the tier is free and a network_acl_head row stands, and while api keeps the log it stopped.
func NetworkLogLocal(ctx context.Context, networkId server.Id) (local bool, inGrace bool, returnErr error) {
	settings := GetNetworkLogLocalSettings()
	if !settings.CommunityLocal && !settings.Unknown {
		return false, false, nil
	}
	tier := NetworkTierOfFresh(ctx, networkId)
	if tier == NetworkTierFree && settings.Unknown {
		return false, false, ErrNetworkLogLocalUnknown
	}
	if tier == NetworkTierFree {
		head, err := GetNetworkAclHead(ctx, networkId)
		if errors.Is(err, ErrNetworkAclHeadUnavailable) {
			return true, false, nil
		}
		if err != nil {
			return true, false, err
		}
		return true, head != nil, nil
	}
	hasGenesis, err := networkLogHasGenesis(ctx, networkId)
	if err != nil {
		return false, false, err
	}
	if hasGenesis {
		handback, err := readConfigLogHandback(ctx, networkId)
		if err != nil {
			return false, false, err
		}
		if handback == nil || handback.adopted != nil || GetNetworkStoragePlan(ctx, networkId).Hosted {
			return false, false, nil
		}
		if settings.Unknown {
			return false, false, ErrNetworkLogLocalUnknown
		}
		return true, true, nil
	}
	local = !GetNetworkStoragePlan(ctx, networkId).Hosted
	if !local {
		if local, err = NetworkHasLocalEnrolledSidecar(ctx, networkId); err != nil {
			return false, false, err
		}
	}
	if local && settings.Unknown {
		return false, false, ErrNetworkLogLocalUnknown
	}
	return local, false, nil
}

// NetworkLogLocal as tier and hosting, the network's plan facts, say it, the head's row standing for entry 0: true for
// Community, a downgrade's grace included, and for a Pro network whose own store took over the log api holds. With nil hosting, the rules before entry 23, only Community's is.
func networkLogLocalOf(tier NetworkTier, hosting *networkStorageHosting) bool {
	if tier == NetworkTierFree {
		return true
	}
	if hosting == nil {
		return false
	}
	if hosting.aclHead {
		return hosting.handedBack && !networkStorageHostedOf(tier, hosting)
	}
	return !networkStorageHostedOf(tier, hosting) || hosting.localEnrolled
}

// Whether Community's rules reach the network, its log a local store's (networkLogLocalOf), read through query from the
// source of truth, never the cache. No cache is refreshed: NetworkTierOfFresh's refresh runs UpdateNetworkVerified,
// whose reconcile reads this, and the caller may hold the zone's locks.
func isNetworkLogLocalWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) bool {
	if !GetNetworkLogLocalSettings().CommunityLocal {
		return false
	}
	_, tierEntitlement := loadNetworkTierWithConn(ctx, query, networkId)
	return tierEntitlement.tier == NetworkTierFree ||
		networkLogLocalOf(tierEntitlement.tier, loadNetworkStorageHostingWithQuery(ctx, query, networkId))
}

// NetworkLogLocal for a process that runs no log store, the compute block, from api's own rows at the source of truth.
func ReadNetworkLogLocal(ctx context.Context, networkId server.Id) (local bool, returnErr error) {
	settings := GetNetworkLogLocalSettings()
	if !settings.CommunityLocal && !settings.Unknown {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			_, tierEntitlement := loadNetworkTierWithConn(ctx, conn, networkId)
			local = networkLogLocalOf(tierEntitlement.tier, loadNetworkStorageHostingWithQuery(ctx, conn, networkId))
		})
	}); r != nil {
		return false, fmt.Errorf("the network's plan did not read: %v", r)
	}
	if local && settings.Unknown {
		return false, ErrNetworkLogLocalUnknown
	}
	return local, nil
}

// Whether api's store holds the network's entry 0. A test replaces it.
var networkLogHasGenesis = func(ctx context.Context, networkId server.Id) (bool, error) {
	tip, err := ConfigTip(ctx, networkId)
	if err != nil {
		return false, err
	}
	return tip != nil, nil
}

// Replaces the check of entry 0, returning a restore function. For tests.
func Testing_SetNetworkLogHasGenesis(hasGenesis func(ctx context.Context, networkId server.Id) (bool, error)) func() {
	previous := networkLogHasGenesis
	networkLogHasGenesis = hasGenesis
	return func() {
		networkLogHasGenesis = previous
	}
}

// The predicate of a network, the statement's argument $1, one of whose live sidecars enrolled while the network's store
// was its own devices': its identity was created at a time no hosted plan covered (D-EVS-80). api keeps no enrollment
// tier, so the plan's own rows decide it: a Team balance's window, a compute tier's paid period as its renewal row keeps
// it (SubscriptionMarketComputeTier), or the period compute_tier holds now. Under the rules before entry 23 every Pro
// balance's window hosts.
func networkLocalEnrolledSql() string {
	hosted := `EXISTS (
		SELECT 1
		FROM transfer_balance
		WHERE
			transfer_balance.network_id = $1 AND
			transfer_balance.pro = true AND
			transfer_balance.start_time <= sidecar_identity.create_time AND
			sidecar_identity.create_time < transfer_balance.end_time
	)`
	if networkStoragePlanRulesLinked() {
		hosted = fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM subscription_renewal
			WHERE
				subscription_renewal.network_id = $1 AND
				subscription_renewal.market = '%s' AND
				subscription_renewal.start_time <= sidecar_identity.create_time AND
				sidecar_identity.create_time < subscription_renewal.end_time
		) OR EXISTS (
			SELECT 1
			FROM compute_tier
			WHERE
				compute_tier.network_id = $1 AND
				compute_tier.state = ANY(%s) AND
				compute_tier.period_start AT TIME ZONE 'UTC' <= sidecar_identity.create_time
		)`, SubscriptionMarketComputeTier, networkStorageHostedTierStatesSql())
		if server.SidecarMg6Linked() {
			hosted += ` OR EXISTS (
				SELECT 1
				FROM transfer_balance
				WHERE
					transfer_balance.network_id = $1 AND
					transfer_balance.pro = true AND
					transfer_balance.tier = 'team' AND
					transfer_balance.start_time <= sidecar_identity.create_time AND
					sidecar_identity.create_time < transfer_balance.end_time
			)`
		}
	}
	return `EXISTS (
		SELECT 1
		FROM sidecar_identity
		WHERE
			sidecar_identity.network_id = $1 AND
			sidecar_identity.revoke_time IS NULL AND
			NOT (` + hosted + `)
	)`
}

// Whether one of the network's live sidecars enrolled while its store was its own devices' (networkLocalEnrolledSql).
// False in a binary that does not link MG1, which holds no identities.
func NetworkHasLocalEnrolledSidecar(ctx context.Context, networkId server.Id) (enrolled bool, returnErr error) {
	if !server.SidecarMg1Linked() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT `+networkLocalEnrolledSql(), networkId).Scan(&enrolled))
		})
	}); r != nil {
		return false, errors.New("the network's enrollments did not read")
	}
	return
}

// The refusal a log POST answers on a local network, nil where api holds the log.
func ConfigLogAppendLocalCheck(ctx context.Context, networkId server.Id) error {
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if local {
		return NewConfigLogLocalStoreError("the network's log is held by its local store")
	}
	return configLogHandbackAppendCheck(ctx, networkId)
}

// The refusal a log read answers on a local network outside a grace, nil where api serves its log.
func ConfigLogReadLocalCheck(ctx context.Context, networkId server.Id) error {
	local, inGrace, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if local && !inGrace {
		return NewConfigLogLocalStoreError("the network's log is held by its local store")
	}
	return nil
}

// base 1's refusal for a network whose sidecars enrolled while its store was its own devices': its Genesis comes with
// the first migration (D-EVS-80).
func ConfigLogBaseOneLocalCheck(ctx context.Context, networkId server.Id) error {
	settings := GetNetworkLogLocalSettings()
	if !settings.CommunityLocal && !settings.Unknown {
		return nil
	}
	enrolled, err := NetworkHasLocalEnrolledSidecar(ctx, networkId)
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if enrolled && settings.Unknown {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: ErrNetworkLogLocalUnknown}
	}
	if enrolled {
		return NewConfigLogLocalStoreError("base 1 of a network whose sidecars enrolled on their own store comes with its first migration")
	}
	return nil
}
