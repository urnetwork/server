package model

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// A fall to Community or a change of Pro storage at api (DESIGN.md §20.7's downgrade row and grace; D-QUOTA-13, D-QUOTA-14, D-QUOTA-17,
// D-QUOTA-19; owner decision 816; storage-tiers-server). network_quota_state's grace_kind and grace_end_time hold it:
//
//	grace_end_time  set once, when the grace pass first takes a network on Community that keeps a hosted log: a
//	                lapse's end, NetworkDowngradeTime + LapseGrace, provisionally (QD-1549's 60 s detector)
//	                (StartNetworkDowngradeGraceInTx, only while it is NULL); moved by a compare-and-set on the old end
//	                when the kind turns out chosen or a first warning went late (MoveNetworkDowngradeGraceEndInTx)
//	grace_change_time  the first pass for Pro at the plan change (QD-1933), independent of later warning delays
//	grace_kind      change for Pro, otherwise lapse or chosen, set once, within a day, from the market's reason
//	                (SetNetworkDowngradeGraceKindInTx, only while it is NULL); NULL reads as a lapse
//	grace_reason    payment_failed where the market said a failed payment ended a lapse's plan, written with the kind;
//	                NULL for every other reason and one not known (network_grace_reason_model.go)
//	cleared         all NULL once paying or upgrading lifts the network, or the deletion ran
//	                (ClearNetworkDowngradeGraceInTx): a payment's own transaction clears them
//	                (endPaidNetworkDowngradeGraceInTx), the pass those it leaves
//
// A grace ends in deletion, so only a network whose hosted log the person moved home has one (owner decision 1188;
// network_log_hosted.go).
//
// The pass that writes them is storage-grace-pass's; this file holds the state and its readers. A Community network's
// hosted storage is 0 and never over a limit (networkStorageLimitByteCount), so a grace is the one way its hosted store
// shows on the over-limit list: read-only whatever enforce_sidecar_limits says (GetQuotaOverLimit's GraceNetworks),
// its lapse's mail deposits taken while the hosted count is under the paid limit it fell from
// (PaidStorageLimitByteCount, D-MAIL-20). Devices read the kind and end in QuotaLimits (NetworkQuotaLimits) from a
// snapshot, with no Postgres read on a warm path (R-QUOTA-5).
//
// Since entry 23 (DESIGN-SECOND-PASS.md §48.11, Q-TIER-36; network_storage_plan_model.go) a grace is only for hosted
// bytes a plan included: a store charged on credits, a compute plan's or a Team's or one kept after a fall from either,
// takes no grace, its 90-day and 30-day keeps no longer applying, and the snapshot carries the facts that decide it.

type NetworkDowngradeGraceSettings struct {
	// A lapse's grace, from NetworkDowngradeTime to the deletion: 90 days (§20.7).
	LapseGrace time.Duration
	// A chosen downgrade's grace: 30 days (§20.7).
	ChosenGrace time.Duration
	// How long a process keeps a network's snapshot (NetworkDowngradeGraceOf) before it reads again: producers cache
	// limits 5 s (§20.7), so a grace shows within about two of their reads.
	SnapshotTtl time.Duration
	// The most networks the snapshot keeps; past it the oldest go first.
	SnapshotMaxNetworkCount int
}

// The shorter of the two graces.
func (self *NetworkDowngradeGraceSettings) shortest() time.Duration {
	return min(self.LapseGrace, self.ChosenGrace)
}

func DefaultNetworkDowngradeGraceSettings() *NetworkDowngradeGraceSettings {
	return &NetworkDowngradeGraceSettings{
		LapseGrace:              90 * 24 * time.Hour,
		ChosenGrace:             30 * 24 * time.Hour,
		SnapshotTtl:             5 * time.Second,
		SnapshotMaxNetworkCount: 65536,
	}
}

var networkDowngradeGraceSettings = DefaultNetworkDowngradeGraceSettings()

// The process's settings.
func GetNetworkDowngradeGraceSettings() *NetworkDowngradeGraceSettings {
	return networkDowngradeGraceSettings
}

// Replaces the process's settings, returning a restore function. For tests.
func Testing_SetNetworkDowngradeGraceSettings(settings *NetworkDowngradeGraceSettings) func() {
	prev := networkDowngradeGraceSettings
	networkDowngradeGraceSettings = settings
	networkDowngradeGraceSnapshotLocal.clear()
	return func() {
		networkDowngradeGraceSettings = prev
		networkDowngradeGraceSnapshotLocal.clear()
	}
}

// A grace kind the columns do not hold.
var ErrNetworkDowngradeGraceKind = errors.New("network downgrade grace: unknown grace kind")

// §20.7's kinds, grace_kind's values.
const (
	NetworkDowngradeGraceKindLapse  = sidecar.QuotaGraceKindLapse
	NetworkDowngradeGraceKindChosen = sidecar.QuotaGraceKindChosen
	NetworkDowngradeGraceKindChange = "change"
)

// One network's grace.
type NetworkDowngradeGrace struct {
	NetworkId server.Id
	// lapse or chosen; "" while the market has not given the reason, read as a lapse.
	Kind string
	// NetworkDowngradeGraceReasonPaymentFailed where the market said so of a lapse, else "". Who may be told it is
	// NetworkGraceReasonForClient's to answer.
	Reason string
	// When the hosted copies are deleted.
	EndTime time.Time
	// When the tier it fell from ended (NetworkDowngradeTime); zero where it reads none, as after a renewal that the
	// pass has not yet seen.
	DowngradeTime time.Time
	// The tier it fell from; "" with no DowngradeTime.
	FromTier NetworkTier
	// The storage limit of FromTier, after the network's rows: the room a lapse's mail deposits may fill (D-MAIL-20).
	// Team's is storage_overage_max only where the overage is priced. -1 for none; 0 with no FromTier.
	PaidStorageLimitByteCount int64
	// The hosted stored-byte count beside it.
	StoredByteCount int64
}

// The kind as read: a kind not known yet is a lapse (QD-1549).
func (self *NetworkDowngradeGrace) EffectiveKind() string {
	if self.Kind == NetworkDowngradeGraceKindChosen || self.Kind == NetworkDowngradeGraceKindChange {
		return self.Kind
	}
	return NetworkDowngradeGraceKindLapse
}

// Whether a Community network's hosted storage is limited at all: never (D-QUOTA-13), but for the older tests that
// exercise the storage limit's mechanics on a network with no balance (Testing_SetCommunityStorageLimited).
var communityStorageLimited = false

// Lets a Community network's `storage` limit count again, returning a restore function. For tests of the limit's
// mechanics alone, on networks that hold no balance.
func Testing_SetCommunityStorageLimited(limited bool) func() {
	prev := communityStorageLimited
	communityStorageLimited = limited
	return func() {
		communityStorageLimited = prev
	}
}

// The network's grace from Postgres, nil outside one. Reads the tier it fell from at the source of truth.
func GetNetworkDowngradeGrace(ctx context.Context, networkId server.Id) (grace *NetworkDowngradeGrace, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, ErrNetworkQuotaStateUnavailable
	}
	grace, _ = loadNetworkDowngradeGrace(ctx, networkId)
	return grace, nil
}

// The row's grace and hosted count, the grace nil outside one, and where the person has not moved the hosted
// log home, whose grace the pass clears (network_log_hosted.go).
func loadNetworkDowngradeGrace(ctx context.Context, networkId server.Id) (grace *NetworkDowngradeGrace, storedByteCount int64) {
	var kind, reason *string
	var endTime, changeTime *time.Time
	moved := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT stored_byte_count, grace_kind, grace_end_time, grace_change_time, grace_reason, `+networkLogMovedSql(`network_quota_state.network_id`)+`
				FROM network_quota_state
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&storedByteCount, &kind, &endTime, &changeTime, &reason, &moved))
			}
		})
	})
	if endTime == nil || !moved {
		return nil, storedByteCount
	}
	grace = &NetworkDowngradeGrace{
		NetworkId:       networkId,
		EndTime:         endTime.UTC(),
		StoredByteCount: storedByteCount,
	}
	if kind != nil {
		grace.Kind = *kind
	}
	if reason != nil {
		grace.Reason = *reason
	}
	if grace.Kind == NetworkDowngradeGraceKindChange && changeTime != nil {
		grace.DowngradeTime, grace.FromTier = changeTime.UTC(), networkDowngradeGraceChangeTier(NetworkTierOf(ctx, networkId))
	} else if downgradeTime, fromTier, ok := NetworkDowngradeTime(ctx, networkId); ok {
		grace.DowngradeTime = downgradeTime
		grace.FromTier = fromTier
		grace.PaidStorageLimitByteCount = networkGracePaidStorageLimitByteCount(ctx, networkId, fromTier)
	}
	return grace, storedByteCount
}

// The tier a window with no fall names: Pro's own, and none for a network that never had a plan.
func networkDowngradeGraceChangeTier(tier NetworkTier) NetworkTier {
	if tier == NetworkTierFree {
		return ""
	}
	return tier
}

// The storage limit of the tier a network fell from, after its rows: Pro's `storage`, Team's storage_overage_max
// where the overage is priced and its `storage` where not (networkStorageLimitByteCount; section 8).
//
// It is the room the network had while it paid, under the plan's own limit before entry 23
// (networkPlanStorageLimitByteCount), since a grace holds only bytes a plan included.
func networkGracePaidStorageLimitByteCount(ctx context.Context, networkId server.Id, fromTier NetworkTier) int64 {
	if fromTier == "" || fromTier == NetworkTierFree {
		return 0
	}
	return networkPlanStorageLimitByteCount(fromTier, networkSidecarLimitsOfTier(ctx, networkId, fromTier), &Pro().Team)
}

// One network's snapshot.
type networkDowngradeGraceSnapshotEntry struct {
	grace           *NetworkDowngradeGrace
	storedByteCount int64
	// where its storage lives (network_storage_plan_model.go); nil where entry 23's rules do not hold
	hosting  *networkStorageHosting
	loadTime time.Time
}

// The process's snapshot of each network's grace and hosted count, read again past SnapshotTtl.
type networkDowngradeGraceSnapshot struct {
	stateLock sync.Mutex
	entries   map[server.Id]*networkDowngradeGraceSnapshotEntry
}

var networkDowngradeGraceSnapshotLocal = &networkDowngradeGraceSnapshot{
	entries: map[server.Id]*networkDowngradeGraceSnapshotEntry{},
}

func (self *networkDowngradeGraceSnapshot) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
}

func (self *networkDowngradeGraceSnapshot) forget(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.entries, networkId)
}

// The network's entry, read from Postgres only when there is none or it is older than SnapshotTtl.
func (self *networkDowngradeGraceSnapshot) get(ctx context.Context, networkId server.Id) *networkDowngradeGraceSnapshotEntry {
	settings := networkDowngradeGraceSettings
	now := time.Now()
	self.stateLock.Lock()
	entry, ok := self.entries[networkId]
	self.stateLock.Unlock()
	if ok && now.Sub(entry.loadTime) < settings.SnapshotTtl {
		return entry
	}
	grace, storedByteCount := loadNetworkDowngradeGrace(ctx, networkId)
	hosting := loadNetworkStorageHosting(ctx, networkId)
	entry = &networkDowngradeGraceSnapshotEntry{grace: grace, storedByteCount: storedByteCount, hosting: hosting, loadTime: now}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if maxCount := settings.SnapshotMaxNetworkCount; 0 < maxCount && maxCount <= len(self.entries) {
		// past the most kept, the oldest go first
		var oldestId server.Id
		var oldestTime time.Time
		for id, kept := range self.entries {
			if oldestTime.IsZero() || kept.loadTime.Before(oldestTime) {
				oldestId, oldestTime = id, kept.loadTime
			}
		}
		delete(self.entries, oldestId)
	}
	self.entries[networkId] = entry
	return entry
}

// The network's entry while it is younger than SnapshotTtl, with no read; nil otherwise. A caller holding a
// transaction reads through it on a miss rather than through the snapshot's own connection.
func (self *networkDowngradeGraceSnapshot) peek(networkId server.Id) *networkDowngradeGraceSnapshotEntry {
	settings := networkDowngradeGraceSettings
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok := self.entries[networkId]
	if !ok || settings.SnapshotTtl <= time.Since(entry.loadTime) {
		return nil
	}
	return entry
}

// The network's hosting facts from this process's snapshot, nil where entry 23's rules do not hold.
func networkStorageHostingOf(ctx context.Context, networkId server.Id) *networkStorageHosting {
	if !server.SidecarMg2Linked() {
		return nil
	}
	return networkDowngradeGraceSnapshotLocal.get(ctx, networkId).hosting
}

// The network's hosting facts in tx: the snapshot's while it is warm, else read through tx, which the snapshot does
// not keep.
func networkStorageHostingInTx(ctx context.Context, tx server.PgTx, networkId server.Id) *networkStorageHosting {
	if !networkStoragePlanRulesLinked() {
		return nil
	}
	if entry := networkDowngradeGraceSnapshotLocal.peek(networkId); entry != nil {
		return entry.hosting
	}
	return loadNetworkStorageHostingWithQuery(ctx, tx, networkId)
}

// The network's grace from this process's snapshot, nil outside one: no Postgres read while the snapshot is warm
// (R-QUOTA-5). The caller does not change it.
func NetworkDowngradeGraceOf(ctx context.Context, networkId server.Id) *NetworkDowngradeGrace {
	if !server.SidecarMg2Linked() {
		return nil
	}
	return networkDowngradeGraceSnapshotLocal.get(ctx, networkId).grace
}

// The network's hosted stored-byte count from the same snapshot: 0 with no row.
func networkHostedStoredByteCountOf(ctx context.Context, networkId server.Id) int64 {
	if !server.SidecarMg2Linked() {
		return 0
	}
	return networkDowngradeGraceSnapshotLocal.get(ctx, networkId).storedByteCount
}

// Starts the network's grace with its end, creating its row where it has none: written only while the end is NULL, so
// a rerun keeps the first end. Answers whether it wrote.
func StartNetworkDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id, endTime time.Time) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_quota_state (network_id, grace_end_time)
			VALUES ($1, $2)
			ON CONFLICT (network_id) DO UPDATE
			SET grace_end_time = EXCLUDED.grace_end_time, grace_change_time = NULL, grace_reason = NULL
			WHERE network_quota_state.grace_end_time IS NULL
		`,
		networkId,
		endTime.UTC(),
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return tag.RowsAffected() == 1
}

// Sets a started grace's kind once: written only while it is NULL. Answers whether it wrote.
func SetNetworkDowngradeGraceKindInTx(ctx context.Context, tx server.PgTx, networkId server.Id, kind string) (bool, error) {
	if kind != NetworkDowngradeGraceKindLapse && kind != NetworkDowngradeGraceKindChosen {
		return false, ErrNetworkDowngradeGraceKind
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_kind = $2
			WHERE network_id = $1 AND grace_kind IS NULL AND grace_end_time IS NOT NULL
		`,
		networkId,
		kind,
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return tag.RowsAffected() == 1, nil
}

// Moves a grace's end from oldEndTime to newEndTime, a compare-and-set: nothing moves where the end is not oldEndTime.
// Answers whether it moved.
func MoveNetworkDowngradeGraceEndInTx(ctx context.Context, tx server.PgTx, networkId server.Id, oldEndTime time.Time, newEndTime time.Time) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_end_time = $3
			WHERE network_id = $1 AND grace_end_time = $2
		`,
		networkId,
		oldEndTime.UTC(),
		newEndTime.UTC(),
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return tag.RowsAffected() == 1
}

// Ends the network's grace: its columns NULL. Answers whether it had one.
func ClearNetworkDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_kind = NULL, grace_end_time = NULL, grace_change_time = NULL, grace_reason = NULL
			WHERE network_id = $1 AND (grace_kind IS NOT NULL OR grace_end_time IS NOT NULL)
		`,
		networkId,
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return tag.RowsAffected() == 1
}

// The over-limit list's entry for a network in its grace with storedByteCount (§20.7): a refusal for anything adding
// payload, {storage, 0, count, upgrade}; a mail deposit's refusal nil for a lapse under its paid limit, the paid
// limit's refusal past it, and the same refusal for a chosen downgrade or Pro migration.
func networkDowngradeGraceOverLimit(grace *NetworkDowngradeGrace, storedByteCount int64) *sidecar.QuotaGrace {
	refusal := &sidecar.QuotaRefusal{
		LimitKey: quotaStorageLimitKey,
		Limit:    0,
		Used:     storedByteCount,
		Upgrade:  true,
	}
	entry := &sidecar.QuotaGrace{
		Kind:    grace.Kind,
		EndTime: grace.EndTime,
		Refusal: refusal,
	}
	if grace.EffectiveKind() != NetworkDowngradeGraceKindLapse {
		mailRefusal := *refusal
		entry.MailRefusal = &mailRefusal
		return entry
	}
	paid := grace.PaidStorageLimitByteCount
	if networkStorageOver(storedByteCount, paid) {
		entry.MailRefusal = &sidecar.QuotaRefusal{
			LimitKey: quotaStorageLimitKey,
			Limit:    paid,
			Used:     storedByteCount,
			Upgrade:  true,
		}
	}
	return entry
}
