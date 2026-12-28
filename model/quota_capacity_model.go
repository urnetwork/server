package model

import (
	"context"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Row-counted capacity (DESIGN.md 20.7's Counters, first sentence): entries, custom
// domains, clients and members count exactly, in the transaction that creates the row,
// under a transaction-scoped per-network lock. §12.8's record CAS, §7.5's member routes
// and §14.6's custom-host-add call, in this order:
//
//	LockNetworkQuotaInTx(ctx, tx, networkId)
//	usedCount := <count the network's rows of the kind, in tx>
//	if err := CheckCapacityInTx(ctx, tx, networkId, limitKey, usedCount); err != nil {
//		return err // a *QuotaRefusalError; tx creates nothing
//	}
//	<create the row in tx>
//
// so two transactions racing for the last unit serialize at the lock, and the second
// counts the first's row. The lock is pg_advisory_xact_lock: transaction-scoped, so it is
// safe behind PgBouncer's transaction pooling, where a session lock could outlive its
// transaction on a server another client then gets. Call CheckCapacityInTx only to
// create: zero means not included and refuses creation, and never activation, reads,
// deletes, erasure, export or maintenance (D-QUOTA-2).

// Takes the network's quota lock until tx ends.
func LockNetworkQuotaInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('network_quota:' || $1::uuid::text, 0))`,
		networkId,
	))
}

// Whether the network may create one more of what limitKey counts, having usedCount:
// nil when it may, else a *QuotaRefusalError naming the limit. Nil, with no I/O, while
// enforce_sidecar_limits is false (R-QUOTA-5). A limit of -1 (`none`) always passes, and
// 0 refuses. A key no limit row names reads 0 and refuses, so a limit this build does not
// know fails closed. Reads the limits through tx where the caches miss.
func CheckCapacityInTx(ctx context.Context, tx server.PgTx, networkId server.Id, limitKey string, usedCount int64) error {
	if !Pro().EnforceSidecarLimits {
		return nil
	}
	tier, limits := networkSidecarLimitsWithTier(ctx, tx, networkId)
	limit := limits.Limit(limitKey)
	if limit == proSidecarLimitNone || usedCount < limit {
		return nil
	}
	hasRow := networkSidecarLimitHasRow(ctx, tx, networkId, limitKey)
	return NewQuotaRefusalError(&sidecar.QuotaRefusal{
		LimitKey: limitKey,
		Limit:    limit,
		Used:     usedCount,
		Upgrade:  quotaRefusalUpgrade(tier, limitKey, usedCount, hasRow),
	})
}

// The network's effective limits as GET /sidecar/limits and Quota.Limits answer them
// (D-QUOTA-11): its tier, then every key's limit after its network_sidecar_limit rows,
// the sidecar_abuse: keys among them, directory_* included, so §21.7's tightening reaches
// daemons and readers. It reports the limits as configured whether or not
// enforce_sidecar_limits is on, as ProConfig.FeatureEnabled reports the plan, and the
// switch beside them as Enforced, which a daemon's or a reader's local pre-checks follow,
// refusing on a limit only while it is true (§20.5; owner decision 520).
//
// Under entry 23 (DESIGN-SECOND-PASS.md §48.11; network_storage_plan_model.go) `storage` says where the
// network stores, unless a row sets it: none where the hosted store is current, a compute plan's or a
// Team's, the balance bounding it, and 0, no hosted quota, on Community and Pro, whose stores are local
// islands, so a device reads hosted from a nonzero `storage` on Pro (QuotaLimits.Tier says pro for a
// compute plan too). While our servers still hold the log they had, it is the hosted store's own limit.
// StorageIncluded is what the hosted store holds without credit (network_storage_included.go), beside StoredByteCount,
// and nothing where the network stores itself. StorageHosted beside it says so outright, from networkKeepsOwnStorageOf, the one rule api's
// own answers follow, so a device need not work it out from the tier; a binary that does not link MG2 says neither.
// StorageRule says by which rule where the plan and the store differ or the plan keeps no hosted storage: local_store,
// also on a compute plan bought while the network's devices hold its log, until it is adopted here; released on a plan
// that keeps the storage here while the log that went home has not come back, which our servers take back at once; or stays
// while our servers still hold the log they had (network_log_hosted.go), so no screen asks for a move that cannot be made. A grace shows on Community or during Pro's migration (QD-1933), never on credits.
func NetworkQuotaLimits(ctx context.Context, networkId server.Id) *sidecar.QuotaLimits {
	quotaLimits, _ := NetworkQuotaLimitsCounted(ctx, networkId)
	return quotaLimits
}

// NetworkQuotaLimitsCounted as a device's request reads it. Where the log is away on a device it is read anew, past this
// process's snapshot: the device that brought it back asks at once, and hears of it no later than it did.
func NetworkDeviceQuotaLimits(ctx context.Context, networkId server.Id) (*sidecar.QuotaLimits, *time.Time) {
	quotaLimits, storedByteTime := NetworkQuotaLimitsCounted(ctx, networkId)
	if quotaLimits.StorageRule != sidecar.QuotaStorageRuleReleased {
		return quotaLimits, storedByteTime
	}
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return NetworkQuotaLimitsCounted(ctx, networkId)
}

// NetworkQuotaLimits, and when the hosted bytes beside them were counted (QD-1240; DESIGN-COMPUTE 24.10): the read of
// the snapshot they came from, since no row says when a network last stored something, and none should. Nil where api
// keeps no count.
func NetworkQuotaLimitsCounted(ctx context.Context, networkId server.Id) (*sidecar.QuotaLimits, *time.Time) {
	tier, limits := networkSidecarLimitsWithTier(ctx, nil, networkId)
	quotaLimits := &sidecar.QuotaLimits{
		Tier:     string(tier),
		Limits:   limits.Limits(),
		Enforced: Pro().EnforceSidecarLimits,
	}
	if !server.SidecarMg2Linked() {
		return quotaLimits, nil
	}
	// the hosted count, §11.12's wizard's room (QD-1581), where the network stores, and its grace,
	// from the snapshot with no Postgres read on a warm path (R-QUOTA-5)
	counted := networkDowngradeGraceSnapshotLocal.get(ctx, networkId)
	quotaLimits.StoredByteCount = counted.storedByteCount
	storedByteTime := counted.loadTime.UTC().Truncate(time.Millisecond)
	hosting := networkStorageHostingOf(ctx, networkId)
	storageRow := networkStorageRowOf(ctx, nil, networkId)
	if hosting != nil && hosting.logStays && storageRow == nil {
		quotaLimits.Limits[quotaStorageLimitKey] = networkStorageLimitByteCount(tier, limits, &Pro().Team, hosting, false)
	} else if storage, ok := networkQuotaLimitsStorage(tier, hosting); ok && storageRow == nil {
		quotaLimits.Limits[quotaStorageLimitKey] = storage
	}
	hosted := !networkKeepsOwnStorageOf(tier, hosting, storageRow)
	quotaLimits.StorageHosted = &hosted
	if !hosted && storageRow == nil && hosting != nil && (hosting.logAtHome || hosting.logReleased) {
		// a compute plan's network whose devices still hold its log has no hosted quota either
		quotaLimits.Limits[quotaStorageLimitKey] = 0
	}
	if hosted && hosting != nil {
		quotaLimits.StorageIncluded = networkStorageIncludedLimit(tier, hosting, quotaLimits.Limits[quotaStorageLimitKey])
	}
	switch {
	case !hosted && hosting != nil && hosting.logReleased && !networkPlanKeepsOwnStorageOf(tier, hosting, storageRow):
		quotaLimits.StorageRule = sidecar.QuotaStorageRuleReleased
	case !hosted:
		quotaLimits.StorageRule = sidecar.QuotaStorageRuleLocalStore
	case networkPlanKeepsOwnStorageOf(tier, hosting, storageRow):
		quotaLimits.StorageRule = sidecar.QuotaStorageRuleStays
	}
	if !networkStoragePlanHostsOf(tier, hosting) {
		if grace := NetworkDowngradeGraceOf(ctx, networkId); grace != nil && (tier == NetworkTierFree ||
			(tier == NetworkTierPro && grace.Kind == NetworkDowngradeGraceKindChange)) {
			quotaLimits.GraceKind = grace.EffectiveKind()
			endTime := grace.EndTime
			quotaLimits.GraceEndTime = &endTime
		}
	}
	return quotaLimits, &storedByteTime
}
