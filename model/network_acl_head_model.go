package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// §8.17's network_acl_head (§2.8 api-7): for each network with a config repo,
// the newest verified position n of its authorization log, that entry's chain
// digest A_n, and whether its rows hold a document. api's append path raises it
// after each entry it verifies (TEAM-M2-13), and §19.10's restore step from
// verified proj/ entries before the exchange and CreateContract reopen
// (TEAM-M3-02's AdvanceAclHeadsAfterRestore). Nothing lowers it: a position
// at or below the head changes nothing, and a second A_n at the head's own n is
// a fork, refused and counted (§8.9, I-16). The row goes with its network, or
// with its hosted log at a downgrade grace's end (§19.4, D-OPS-23).
//
// The head belongs to migration group MG2, pending until its Gn-out. A binary
// that does not link MG2 refuses to write it and reads no head, so every
// network costs the gate its one map miss (server.SidecarMg2Linked).

// One network's head.
type NetworkAclHead struct {
	NetworkId server.Id
	// n, the projection version
	Version uint64
	// A_n, 32 bytes
	Chain       []byte
	HasDocument bool
}

// Refused: this binary does not link MG2, so the table does not exist for it.
var ErrNetworkAclHeadUnavailable = errors.New("network acl heads are not available")

// Refused: the position is no log position, or the digest no SHA-256.
var ErrNetworkAclHeadInvalid = errors.New("invalid network acl head")

// Refused and counted: a second chain digest at the head's own position.
var ErrNetworkAclHeadFork = errors.New("network acl head fork")

var networkAclHeadForkCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "acl",
	Name:      "head_forks_total",
	Help:      "Network acl head advances refused because a second chain digest arrived at the head's own position (§8.9, I-16)",
})

func init() {
	prometheus.MustRegister(networkAclHeadForkCounter)
}

// Raises networkId's head to (version, chain) with hasDocument, when version is
// above the head's or the network has none. Reports whether this call raised
// it. A version at or below the head changes nothing, and the head's own
// version with another chain is ErrNetworkAclHeadFork.
func AdvanceNetworkAclHead(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (advanced bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkAclHeadUnavailable
	}
	server.Tx(ctx, func(tx server.PgTx) {
		advanced, returnErr = AdvanceNetworkAclHeadInTx(ctx, tx, networkId, version, chain, hasDocument)
	})
	return
}

// AdvanceNetworkAclHead in the caller's transaction, for api's append path and
// the restore step, which advance it beside their own writes.
func AdvanceNetworkAclHeadInTx(ctx context.Context, tx server.PgTx, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkAclHeadUnavailable
	}
	if version == 0 || 1<<63 <= version || len(chain) != sha256.Size {
		return false, ErrNetworkAclHeadInvalid
	}
	result, err := tx.Query(
		ctx,
		`
			INSERT INTO network_acl_head (
				network_id,
				version,
				chain,
				has_document
			)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (network_id) DO UPDATE
			SET
				version = EXCLUDED.version,
				chain = EXCLUDED.chain,
				has_document = EXCLUDED.has_document
			WHERE network_acl_head.version < EXCLUDED.version
			RETURNING xmax = 0
		`,
		networkId,
		int64(version),
		chain,
		hasDocument,
	)
	advanced, first := false, false
	server.WithPgResult(result, err, func() {
		if result.Next() {
			advanced = true
			server.Raise(result.Scan(&first))
		}
	})
	if first {
		// the network's first head says api holds its log, whichever way the log came (network_log_hosted.go)
		holdNetworkLogInTx(ctx, tx, networkId, server.NowUtc())
	}
	if advanced {
		return true, nil
	}
	// the head stands at or above version: only the same position with another
	// digest says anything, and it says fork
	var headVersion int64
	var headChain []byte
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT version, chain
			FROM network_acl_head
			WHERE network_id = $1
		`,
		networkId,
	).Scan(&headVersion, &headChain))
	if uint64(headVersion) == version && string(headChain) != string(chain) {
		networkAclHeadForkCounter.Inc()
		glog.Errorf("[acl][%s]a second chain digest at the head's position %d\n", networkId, version)
		return false, ErrNetworkAclHeadFork
	}
	return false, nil
}

// One network's head, or nil when it has none.
func GetNetworkAclHead(ctx context.Context, networkId server.Id) (head *NetworkAclHead, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, ErrNetworkAclHeadUnavailable
	}
	server.Db(ctx, func(conn server.PgConn) {
		head, returnErr = getNetworkAclHeadIn(ctx, conn, networkId)
	})
	return
}

func getNetworkAclHeadIn(ctx context.Context, conn server.PgQuerier, networkId server.Id) (*NetworkAclHead, error) {
	head := &NetworkAclHead{NetworkId: networkId}
	var version int64
	err := conn.QueryRow(ctx, `SELECT version, chain, has_document FROM network_acl_head WHERE network_id=$1`, networkId).
		Scan(&version, &head.Chain, &head.HasDocument)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	head.Version = uint64(version)
	return head, nil
}

// Every network's head, for ACL-M4-01's 5 s snapshot: a network the map lacks
// has no config repo, and the gate skips it with one miss (R-ACL-8).
//
// A network in a downgrade's grace is left out too (question
// storage-plan-gates-in-grace, QD-1546; D-OPS-23, FI-34): its head row stands
// through the grace, but api's log is frozen at its tip and only evs's and
// gkm's gates judge that state, for the hosted copies; every other gate treats
// the network as Community's, one with no config repo, with api's local_store
// marker on the internal route beside it. The grace is network_quota_state's
// grace_end_time (network_downgrade_grace_model.go), read in the same query, so
// a network shows here as in a grace only once the grace pass has started it,
// enforcing its stale policy until then, the closed direction. A Team that pays
// again is here from its payment's commit: the transaction that writes the
// balance making it pro or team clears its grace
// (endPaidNetworkDowngradeGraceInTx). Any other network whose log waits for its
// hand-back after the person moved it home stays out, a grace or none, and on a
// compute plan too: its log goes on at its own store until it is back
// (NetworkLogLocal), and api's copy is a policy its devices left behind. Any
// other Community network outside a grace that api holds no log of has no head
// row at all.
// The tick tasks skip a network during grace and while a renewal awaits its hand-back.
// §19.10's restore reads every head, a grace's included (getNetworkAclHeads).
func GetNetworkAclHeads(ctx context.Context) (heads map[server.Id]*NetworkAclHead, returnErr error) {
	return getNetworkAclHeads(ctx, true)
}

// Every network's head, leaving out a network in a downgrade's grace where
// leaveOutGraces (GetNetworkAclHeads). §19.10's restore step
// (AdvanceAclHeadsAfterRestore) takes every head, leaveOutGraces false: a
// grace's head stands through the grace (D-OPS-23) as api's last state, which
// evs's and gkm's gates judge and the grace's deletion copies into the holds
// that cover it, so a restored head below the store's tip advances in a grace
// too, whatever Community's rule says.
func getNetworkAclHeads(ctx context.Context, leaveOutGraces bool) (heads map[server.Id]*NetworkAclHead, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, ErrNetworkAclHeadUnavailable
	}
	sql := `
		SELECT network_id, version, chain, has_document
		FROM network_acl_head
	`
	args := []any{}
	if leaveOutGraces {
		sql = `
			SELECT network_acl_head.network_id, network_acl_head.version, network_acl_head.chain, network_acl_head.has_document
			FROM network_acl_head
			LEFT JOIN network_quota_state ON network_quota_state.network_id = network_acl_head.network_id
			LEFT JOIN network_config_handback ON
				network_config_handback.network_id = network_acl_head.network_id AND
				network_config_handback.adopted_version IS NULL
			WHERE
				NOT (` + networkInDowngradeGraceSql() + `) AND
				(
					network_config_handback.network_id IS NULL OR
					` + networkLogStaysSql("network_acl_head.network_id") + ` OR
					` + networkPlanHoldsLogSql("network_acl_head.network_id", 1) + `
				)
		`
		args = append(args, server.NowUtc())
	}
	heads = map[server.Id]*NetworkAclHead{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			sql,
			args...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				head := &NetworkAclHead{}
				var version int64
				server.Raise(result.Scan(&head.NetworkId, &version, &head.Chain, &head.HasDocument))
				head.Version = uint64(version)
				heads[head.NetworkId] = head
			}
		})
	})
	return
}

// A network in a downgrade's grace as api's log reads it, on
// network_quota_state: the grace pass has started its grace, grace_end_time
// set (network_downgrade_grace_model.go), and the person moved the log home
// (network_log_hosted.go). GetNetworkAclHeads leaves such a network out and
// the tick tasks skip it.
func networkInDowngradeGraceSql() string {
	return `network_quota_state.grace_end_time IS NOT NULL AND ` + networkLogMovedSql(`network_quota_state.network_id`)
}

// The tick tasks skip the hosted copy through a fall's grace and until a renewal's hand-back completes.
func NetworkAclLogFrozenInGrace(ctx context.Context, networkId server.Id) (frozen bool, returnErr error) {
	if !configLogHandbackEnabled() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1
						FROM network_quota_state
						WHERE network_quota_state.network_id = $1 AND `+networkInDowngradeGraceSql()+`
					) OR EXISTS (
						SELECT 1 FROM network_config_handback
						WHERE network_id = $1 AND adopted_version IS NULL
					)
				`,
				networkId,
			).Scan(&frozen))
		})
	}); r != nil {
		return false, fmt.Errorf("the network's grace or hand-back did not read: %v", r)
	}
	return frozen, nil
}

// The gates' own fact beside api's local_store marker (sidecar.AclGateApiSource.CommunityTier;
// storage-community-gates, D-ACL-26, §8.9), as a gate host that holds Postgres reads
// it, connect's and dns's: whether the network keeps its own storage
// (NetworkKeepsOwnStorage, its caches first), as Community does, Pro without a
// compute plan (§11.13.1), and a compute plan whose log is still with its own
// devices. So such a network's load ends as a local store, and a
// marker for a hosted network fails the load as before. A read that fails answers an
// error, which fails the load too, the closed direction.
func AclGateCommunityTier(ctx context.Context, networkId server.Id) (community bool, returnErr error) {
	if r := server.HandleError(func() {
		community = NetworkKeepsOwnStorage(ctx, networkId)
	}); r != nil {
		return false, fmt.Errorf("where the network's storage is did not read: %v", r)
	}
	return community, nil
}

// AclGateCommunityTier as a gate host with no Postgres reads it, sockets', and
// smtpedge's beside its gate facts: from quota's limits for the network, as api's
// internal limits route answers them, by the rule the network's own devices read them
// by (sidecar.QuotaLimitsKeepOwnStorage; §20.5). No quota, a read that fails, and
// limits that name no tier or one this build does not know answer an error, which
// fails the load.
func AclGateCommunityTierOfQuota(ctx context.Context, quota sidecar.Quota, networkId server.Id) (community bool, returnErr error) {
	if quota == nil {
		return false, errors.New("no quota reads the network's tier")
	}
	limits, err := quota.Limits(ctx, connect.Id(networkId))
	if err != nil {
		return false, err
	}
	if limits == nil || limits.Tier == "" {
		return false, errors.New("the network's limits name no tier")
	}
	own, known := sidecar.QuotaLimitsKeepOwnStorage(limits)
	if !known {
		return false, fmt.Errorf("the network's limits name a tier this build does not know: %q", limits.Tier)
	}
	return own, nil
}

// A page of the networks with a head, every network with a config repo, in id
// order after afterNetworkId (nil from the first), at most limit: what a reader
// that walks every network's log pages through, as taskworker's gkm reconciler
// does at its start (§10.6's networks row, owner decision 371). A range of the
// primary key, so a page reads limit rows however many networks there are. A
// read that fails answers an error, never a short page, so a caller's cursor
// does not pass networks it did not read.
func ListNetworkAclHeadNetworkIds(ctx context.Context, afterNetworkId *server.Id, limit int) (networkIds []server.Id, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, ErrNetworkAclHeadUnavailable
	}
	networkIds = []server.Id{}
	if limit <= 0 {
		return networkIds, nil
	}
	after := server.Id{}
	if afterNetworkId != nil {
		after = *afterNetworkId
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT network_id
					FROM network_acl_head
					WHERE $1 < network_id
					ORDER BY network_id
					LIMIT $2
				`,
				after,
				limit,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					server.Raise(result.Scan(&networkId))
					networkIds = append(networkIds, networkId)
				}
			})
		})
	}); r != nil {
		return nil, errors.New("network_acl_head's page of networks did not read")
	}
	return networkIds, nil
}

// One network's head in tx, or nil when it has none.
func getNetworkAclHeadInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (*NetworkAclHead, error) {
	return getNetworkAclHeadIn(ctx, tx, networkId)
}

// Locks networkId's head row until tx ends and answers it, nil when the network
// has none: no advance moves the head between this read and what tx then does
// with it. A downgrade grace's end reads it so, and removes the head it read,
// never one a hand-back raised meanwhile (FinishDowngradeGraceDelete).
func lockNetworkAclHeadInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (*NetworkAclHead, error) {
	head := &NetworkAclHead{NetworkId: networkId}
	var version int64
	err := tx.QueryRow(ctx, `SELECT version, chain, has_document FROM network_acl_head WHERE network_id=$1 FOR UPDATE`, networkId).
		Scan(&version, &head.Chain, &head.HasDocument)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	head.Version = uint64(version)
	return head, nil
}

// Removes networkId's head in the network's deletion transaction, or in a
// downgrade grace's end once the hosted log's repos are shredded or held
// (storage-grace-delete; FinishDowngradeGraceDelete), the two ways the row goes.
// Each copies the row into the network's live holds first. What is kept of a
// hosted log's move (network_log_hosted, network_log_arrival and
// network_storage_move) goes with it.
func removeNetworkAclHeadInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_acl_head
			WHERE network_id = $1
		`,
		networkId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_log_hosted
			WHERE network_id = $1
		`,
		networkId,
	))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_log_arrival WHERE network_id = $1`, networkId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_storage_move WHERE network_id = $1`, networkId))
}
