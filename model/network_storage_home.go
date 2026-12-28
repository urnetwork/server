package model

// Whether a network that moved its log home left everything with us behind for good (owner decision 1585;
// network_downgrade_grace_pass.go). network_log_hosted's moved_time says when our servers stopped the log, and that comes
// before the network's own store is checked: until each repo is proven whole there, the copies here may be the only whole
// ones. So no day is fixed, no mail goes out and nothing is deleted by the move alone. evs lets a repo go as moved only
// once the store that took it has proven that it holds all of it, so every repo moved is the proof, and evs frees what is
// left of each one's content at once. What the days are for is the rest: the log, its head, the tombstones and the keys of
// the network's devices.
//
// The proof is asked wherever a grace starts, warns or ends, and the deletion reads each repo again itself
// (sidecarrestore/network_evs_delete.go).

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server"
)

// Nothing in this process can read the network's repos.
var ErrNetworkStorageHomeUnavailable = errors.New("network storage home: nothing here reads the network's repos")

// Whether every repo of the network left our servers, by what evs holds of each, and when the last one did, zero where
// none had anything here. An error, never a yes, where the log or a repo does not read.
type NetworkStorageHome func(ctx context.Context, networkId server.Id) (homeTime time.Time, home bool, returnErr error)

var networkStorageHome atomic.Pointer[NetworkStorageHome]

// Sets what reads it. taskworker does at init, since only it has an evs host. nil for nothing.
func SetNetworkStorageHome(read NetworkStorageHome) {
	if read == nil {
		networkStorageHome.Store(nil)
		return
	}
	networkStorageHome.Store(&read)
}

// SetNetworkStorageHome with a restore function. For tests.
func Testing_SetNetworkStorageHome(read NetworkStorageHome) func() {
	prev := networkStorageHome.Load()
	SetNetworkStorageHome(read)
	return func() {
		networkStorageHome.Store(prev)
	}
}

// Reads through what was set, outside any transaction, since it reads the stores.
func readNetworkStorageHome(ctx context.Context, networkId server.Id) (homeTime time.Time, home bool, returnErr error) {
	read := networkStorageHome.Load()
	if read == nil {
		return time.Time{}, false, ErrNetworkStorageHomeUnavailable
	}
	homeTime, home, returnErr = (*read)(ctx, networkId)
	if returnErr != nil || !home {
		return time.Time{}, false, returnErr
	}
	return homeTime.UTC(), true, nil
}

// Whether the plan of a network of tier with hosting keeps its store with us now: a compute plan's or a Team's. A plan
// that ended says nothing here, unlike networkStorageOnCreditsOf: once the network's storage is home, no plan it once had
// keeps what it left. Never with nil hosting, the rules before entry 23, where the tier alone decides.
func networkStoragePlanHostsOf(tier NetworkTier, hosting *networkStorageHosting) bool {
	return hosting != nil && networkStorageHostedOf(tier, hosting)
}

// networkStoragePlanHostsOf read in tx at the source of truth.
func networkStoragePlanHostsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if !networkStoragePlanRulesLinked() {
		return false
	}
	_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
	return networkStoragePlanHostsOf(tierEntitlement.tier, loadNetworkStorageHostingWithQuery(ctx, tx, networkId))
}

// networkStoragePlanHostsOf at now, a statement's argument, for the network that the SQL expression networkId names, as
// SQL. Only where entry 23's rules are linked.
func networkStoragePlanHostsSql(networkId string, now string) string {
	team := ``
	if server.SidecarMg6Linked() {
		team = fmt.Sprintf(` OR EXISTS (
			SELECT 1
			FROM transfer_balance team
			WHERE team.network_id = %s AND team.pro = true AND team.tier = 'team' AND team.start_time <= %s AND %s < team.end_time
		)`, networkId, now, now)
	}
	return `(` + networkStorageComputePlanSql(networkId) + team + `)`
}

// Whether the log of the network that the SQL expression networkId names is on its way here, or a part of it lies here,
// as SQL (network_log_arrival.go).
func networkLogArrivingSql(networkId string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM network_log_arrival arrival
		WHERE arrival.network_id = %s AND (
			arrival.state IN (%d, %d) OR (arrival.state = %d AND arrival.version IS NOT NULL)
		)
	)`, networkId, NetworkLogArrivalReserved, NetworkLogArrivalWriting, NetworkLogArrivalEnded)
}

// Whether the network's log is on its way here, read in tx.
func networkLogArrivingInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (arriving bool) {
	server.Raise(tx.QueryRow(ctx, `SELECT `+networkLogArrivingSql(`$1`), networkId).Scan(&arriving))
	return
}
