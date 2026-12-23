package model

// Whether api holds a network's authorization log or a local store does (DESIGN.md §7.9's upgrade, downgrade and
// handoff rows; D-TEAM-36; D-EVS-80; owner decision 816; storage-log-adopt-server). A Community network keeps its log
// in its own storage service, so api appends nothing to it: the log's POSTs answer 409 local_store from
// NetworkDowngradeTime on, and a read answers api's copy only through a downgrade's grace, while network_acl_head
// stands. A paid network whose sidecars enrolled while it was Community also keeps its log locally until the upgrade's
// first migration adopts it (POST /network/config/adopt, config_log_adopt.go), which brings entry 0 with it
// (question storage-plan-upgrade-before-adoption, QD-1578), so api takes no base 1 for it meanwhile.
//
// Every read here is fresh: the tier from the source of truth (NetworkTierOfFresh), entry 0 from the store and the
// head from Postgres, since an answer here decides whether an append is taken.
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
	"net/http"
	"sync/atomic"

	"github.com/urnetwork/server"
)

// The refusal's code: the network's log is held by a local store.
const ConfigLogCodeLocalStore = "local_store"

type NetworkLogLocalSettings struct {
	// Whether Community's rules hold at api: a free network's log is local, and a paid one's until its adoption.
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
// the tier is free, or the network is paid with no entry 0 at api and a Community-enrolled sidecar; in grace when the
// tier is free and a network_acl_head row stands.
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
		return false, false, nil
	}
	enrolled, err := NetworkHasCommunityEnrolledSidecar(ctx, networkId)
	if err != nil {
		return false, false, err
	}
	if enrolled && settings.Unknown {
		return false, false, ErrNetworkLogLocalUnknown
	}
	return enrolled, false, nil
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

// Whether one of the network's live sidecars enrolled while it was Community: its identity was created at a time no
// Pro balance's window covered (D-EVS-80). api keeps no enrollment tier, so the balance windows decide it. False in a
// binary that does not link MG1, which holds no identities.
func NetworkHasCommunityEnrolledSidecar(ctx context.Context, networkId server.Id) (enrolled bool, returnErr error) {
	if !server.SidecarMg1Linked() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1
						FROM sidecar_identity
						WHERE
							sidecar_identity.network_id = $1 AND
							sidecar_identity.revoke_time IS NULL AND
							NOT EXISTS (
								SELECT 1
								FROM transfer_balance
								WHERE
									transfer_balance.network_id = $1 AND
									transfer_balance.pro = true AND
									transfer_balance.start_time <= sidecar_identity.create_time AND
									sidecar_identity.create_time < transfer_balance.end_time
							)
					)
				`,
				networkId,
			).Scan(&enrolled))
		})
	}); r != nil {
		return false, errors.New("community enrollment did not read")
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

// base 1's refusal for a network whose sidecars enrolled while it was Community: its Genesis comes with the first
// migration (D-EVS-80).
func ConfigLogBaseOneLocalCheck(ctx context.Context, networkId server.Id) error {
	settings := GetNetworkLogLocalSettings()
	if !settings.CommunityLocal && !settings.Unknown {
		return nil
	}
	enrolled, err := NetworkHasCommunityEnrolledSidecar(ctx, networkId)
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if enrolled && settings.Unknown {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: ErrNetworkLogLocalUnknown}
	}
	if enrolled {
		return NewConfigLogLocalStoreError("base 1 of a network with Community-enrolled sidecars comes with its first migration")
	}
	return nil
}
