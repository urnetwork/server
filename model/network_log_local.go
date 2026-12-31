package model

// Whether api holds a network's authorization log or a local store does (DESIGN.md §7.9's upgrade, downgrade and
// handoff rows; D-TEAM-36; D-EVS-80; owner decision 816; storage-log-adopt-server). A network that keeps its own
// storage, Community's or Pro's without a compute plan (§11.13.1; NetworkKeepsOwnStorage), keeps its log in its own
// storage service, so api appends nothing to it: the log's POSTs answer 409 local_store from NetworkDowngradeTime on,
// and a read answers api's copy only through a downgrade's grace, while network_acl_head stands. A network on a
// compute plan or a Team whose sidecars enrolled while it kept its own storage also keeps its log locally until
// the upgrade's first migration adopts it (POST /network/config/adopt, config_log_adopt.go), which brings entry 0 with
// it (question storage-plan-upgrade-before-adoption, QD-1578), so api takes no base 1 for it meanwhile.
//
// Every read here is fresh: where the network's storage is from the source of truth (NetworkKeepsOwnStorageFresh),
// entry 0 from the store and the head from Postgres, since an answer here decides whether an append is taken.
//
// A network whose log api holds already is not local, whatever its plan, until the person moved it home (owner decision
// 1188; network_log_hosted.go): api takes its appends and serves its reads as before the rule.
//
// The rule for a network that api holds no log of has no switch: our servers never keep the log or the files of a
// network whose plan keeps its own storage (owner decision 1493). NetworkLogLocalSettings.MoveHome is the move of a log
// api holds, which is on. It goes out with the evs that lets a repo go only on the new holder's proof of it
// (evsservice/move_proof.go), never before: what our servers delete after a move rests on that (network_storage_home.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The refusal's code: the network's log is held by a local store.
const ConfigLogCodeLocalStore = "local_store"

type NetworkLogLocalSettings struct {
	// Whether a person's own app can move a log api holds home (network_log_hosted.go). Off, every such log stays, and
	// no downgrade's grace starts, stands or comes due, since it would end in deleting what the person cannot take, and
	// no day after a plan's end is fixed, told or kept (network_plan_end_notice.go). StorageMoveHomeTime in sidecar's
	// ledger settings stays zero with it on: a suspension deletes nothing by itself (owner decision 1203).
	MoveHome bool
}

func DefaultNetworkLogLocalSettings() *NetworkLogLocalSettings {
	return &NetworkLogLocalSettings{
		MoveHome: true,
	}
}

// The process's settings, replaced whole and never changed in place.
var networkLogLocalSettings = func() *atomic.Pointer[NetworkLogLocalSettings] {
	settings := &atomic.Pointer[NetworkLogLocalSettings]{}
	settings.Store(DefaultNetworkLogLocalSettings())
	return settings
}()

func GetNetworkLogLocalSettings() *NetworkLogLocalSettings {
	return networkLogLocalSettings.Load()
}

// Replaces the process's settings, returning a restore function. For tests and the process's config.
func Testing_SetNetworkLogLocalSettings(settings *NetworkLogLocalSettings) func() {
	previous := networkLogLocalSettings.Swap(settings)
	return func() {
		networkLogLocalSettings.Store(previous)
	}
}

// 409 local_store: the network's log is held by a local store.
func NewConfigLogLocalStoreError(text string) *ConfigLogError {
	return &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeLocalStore, Err: errors.New(text)}
}

// Whether the network's log is local, and whether api still serves its copy through a downgrade's grace: never local
// while api holds it and the person has not moved it home; else local when the network keeps its own storage, or is
// hosted with no entry 0 at api and a sidecar enrolled while it kept its own, or with its log on its way here and not
// here whole; in grace when it keeps its own and a network_acl_head row stands. A read that fails is an error and never
// a raise, so that whoever asks answers that it cannot say now.
func NetworkLogLocal(ctx context.Context, networkId server.Id) (local bool, inGrace bool, returnErr error) {
	if r := server.HandleError(func() {
		local, inGrace, returnErr = networkLogLocal(ctx, networkId)
	}); r != nil {
		return false, false, errors.New("where the network's log is did not read")
	}
	return
}

// NetworkLogLocal, whose reads of the plan raise where they fail.
func networkLogLocal(ctx context.Context, networkId server.Id) (local bool, inGrace bool, returnErr error) {
	if stays, err := networkLogStays(ctx, networkId); err != nil || stays {
		return false, false, err
	}
	if NetworkKeepsOwnStorageFresh(ctx, networkId) {
		head, err := GetNetworkAclHead(ctx, networkId)
		if errors.Is(err, ErrNetworkAclHeadUnavailable) {
			return true, false, nil
		}
		if err != nil {
			return true, false, err
		}
		return true, head != nil, nil
	}
	// a log on its way here from a device is the device's until the whole of it is here, whatever of it lies here already
	// (network_log_arrival.go)
	if arriving, err := networkLogArriving(ctx, networkId); err != nil || arriving {
		return arriving, false, err
	}
	hasGenesis, err := networkLogHasGenesis(ctx, networkId)
	if err != nil || hasGenesis {
		return false, false, err
	}
	enrolled, err := NetworkHasCommunityEnrolledSidecar(ctx, networkId)
	if err != nil {
		return false, false, err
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

// Whether one of the network's live sidecars enrolled while it kept its own storage, as Community or on Pro without a
// compute plan (D-EVS-80), or took the place of one that did: that one's identity was created at a time no hosted plan
// covered. api keeps no enrollment plan, so the plans' windows decide it: a Team balance's; a compute plan's periods, one
// subscription_renewal row each (SubscriptionMarketComputeTier); and its period now, which its compute_tier row holds and
// a payment's retry runs on past the row's end. Where a `storage` row gives the network a hosted quota
// (networkKeepsOwnStorageOf), and in a binary that does not link the compute ledger, Pro is hosted too and every Pro
// balance's window covers. False in a binary that does not link MG1, which holds no identities.
//
// A sidecar that enrolled later stands for one that is gone, where the network was never without a live one since: it
// was let in by the devices that held the log, so a person who replaces a phone still has the log at home. One whose
// last device went begins anew.
func NetworkHasCommunityEnrolledSidecar(ctx context.Context, networkId server.Id) (enrolled bool, returnErr error) {
	if !server.SidecarMg1Linked() {
		return false, nil
	}
	if r := server.HandleError(func() {
		storageRow := networkStorageRowOf(ctx, nil, networkId)
		proHosted := !networkStoragePlanRulesLinked() || storageRow != nil && *storageRow != 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT `+networkCommunityEnrolledSidecarSql(proHosted),
				networkId,
			).Scan(&enrolled))
		})
	}); r != nil {
		return false, errors.New("community enrollment did not read")
	}
	return
}

// NetworkHasCommunityEnrolledSidecar's read as an SQL expression, whose $1 is the network: every Pro balance's window
// covers an enrollment where proHosted, else a Team's and a compute plan's alone.
func networkCommunityEnrolledSidecarSql(proHosted bool) string {
	covers := []string{}
	balance := `
		SELECT 1
		FROM transfer_balance
		WHERE
			transfer_balance.network_id = $1 AND
			transfer_balance.pro = true AND
			transfer_balance.start_time <= sidecar_identity.create_time AND
			sidecar_identity.create_time < transfer_balance.end_time`
	if proHosted {
		covers = append(covers, balance)
	} else if server.SidecarMg6Linked() {
		covers = append(covers, balance+` AND
			transfer_balance.tier = 'team'`)
	}
	if networkStoragePlanRulesLinked() {
		covers = append(covers, `
		SELECT 1
		FROM subscription_renewal
		WHERE
			subscription_renewal.network_id = $1 AND
			subscription_renewal.market = '`+SubscriptionMarketComputeTier+`' AND
			subscription_renewal.start_time <= sidecar_identity.create_time AND
			sidecar_identity.create_time < subscription_renewal.end_time`, fmt.Sprintf(`
		SELECT 1
		FROM compute_tier
		WHERE
			compute_tier.network_id = $1 AND
			compute_tier.state <> %d AND
			compute_tier.period_start <= sidecar_identity.create_time`, int16(sidecarmodel.ComputeTierStateEnded)))
	}
	where := ""
	for _, cover := range covers {
		where += " AND\n\t\tNOT EXISTS (" + cover + "\n\t\t)"
	}
	return `(
		EXISTS (
			SELECT 1
			FROM sidecar_identity
			WHERE
				sidecar_identity.network_id = $1 AND
				sidecar_identity.revoke_time IS NULL` + where + `
		) OR
		EXISTS (
			SELECT 1 FROM sidecar_identity WHERE sidecar_identity.network_id = $1 AND sidecar_identity.revoke_time IS NULL
		) AND
		EXISTS (
			SELECT 1
			FROM sidecar_identity
			WHERE
				sidecar_identity.network_id = $1 AND
				NOT EXISTS (
					SELECT 1
					FROM sidecar_identity gone
					WHERE
						gone.network_id = $1 AND
						sidecar_identity.create_time <= gone.revoke_time AND
						NOT EXISTS (
							SELECT 1
							FROM sidecar_identity other
							WHERE
								other.network_id = $1 AND
								other.create_time <= gone.revoke_time AND
								(other.revoke_time IS NULL OR gone.revoke_time < other.revoke_time)
						)
				)` + where + `
		)
	)`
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

// base 1's refusal for a network whose sidecars enrolled while it kept its own storage: its Genesis comes with the
// first migration (D-EVS-80). A network whose log api took already sends base 1 again only as the retry of it.
func ConfigLogBaseOneLocalCheck(ctx context.Context, networkId server.Id) error {
	if stays, err := networkLogStays(ctx, networkId); err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	} else if stays {
		return nil
	}
	if arriving, err := networkLogArriving(ctx, networkId); err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	} else if arriving {
		return NewConfigLogLocalStoreError("a move of the network's log stands")
	}
	enrolled, err := NetworkHasCommunityEnrolledSidecar(ctx, networkId)
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if enrolled {
		return NewConfigLogLocalStoreError("base 1 of a network with Community-enrolled sidecars comes with its first migration")
	}
	return nil
}
