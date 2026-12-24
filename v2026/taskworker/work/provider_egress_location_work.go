package work

import (
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

type RemoveExpiredProviderEgressLocationsArgs struct{}

type RemoveExpiredProviderEgressLocationsResult struct{}

// The sweep runs hourly, so a probe's egress key, class and carrier go within
// the hour after model.ProviderEgressKeyRetention, and a location within the
// hour after model.ProviderEgressLocationMaxAge.
const removeExpiredProviderEgressLocationsInterval = time.Hour

func ScheduleRemoveExpiredProviderEgressLocations(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredProviderEgressLocations,
		&RemoveExpiredProviderEgressLocationsArgs{},
		clientSession,
		task.RunOnce("remove_expired_provider_egress_locations"),
		task.RunAt(server.NowUtc().Add(removeExpiredProviderEgressLocationsInterval)),
		// the blackhole and quota retention are each bounded by their own run
		// budget, about 30 s while a backlog drains
		task.MaxTime(10*time.Minute),
	)
}

// RemoveExpiredProviderEgressLocations drops probed locations past their trust
// window, ProviderEgressLocationMaxAge, which every reader already ignores, so
// a provider that stops being probed falls back to the mmdb path (owner
// 2026-12-12: probed egresses 7 days). The keyed egress, its class and its
// carrier go from a row ProviderEgressKeyRetention after its probe, as long as
// their readers trust them. A provider that stops providing loses its row at
// once (model.SetProvide).
func RemoveExpiredProviderEgressLocations(
	_ *RemoveExpiredProviderEgressLocationsArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredProviderEgressLocationsResult, error) {
	now := server.NowUtc()
	minObservedAt := now.Add(-model.ProviderEgressLocationMaxAge)
	model.RemoveExpiredProviderEgressLocations(clientSession.Ctx, minObservedAt)
	model.ClearExpiredProviderEgressKeys(clientSession.Ctx, now.Add(-model.ProviderEgressKeyRetention))
	// Old attempts remain scheduling evidence for active eligible no-location
	// providers. The model sweep removes only located, ineligible, inactive, or
	// orphaned rows past this storage horizon.
	minAttemptAt := now.Add(-4 * model.ProviderEgressProbeAttemptBackoff)
	model.RemoveExpiredProviderEgressProbeAttempts(clientSession.Ctx, minAttemptAt)
	// probe priorities of provider intent chains that ended without removing them
	model.RemoveExpiredProviderIntentProbePriorities(clientSession.Ctx, now)
	// blackhole checks a week past their check, and bandwidth reservations of
	// buckets two days past; deleted rows are counted by table
	model.RemoveExpiredProviderBlackholeChecks(clientSession.Ctx, now.Add(-model.ProviderBlackholeCheckRetention))
	model.RemoveExpiredProviderBandwidthQuota(clientSession.Ctx, now.Add(-model.ProviderBandwidthQuotaRetention))
	return &RemoveExpiredProviderEgressLocationsResult{}, nil
}

func RemoveExpiredProviderEgressLocationsPost(
	_ *RemoveExpiredProviderEgressLocationsArgs,
	_ *RemoveExpiredProviderEgressLocationsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveExpiredProviderEgressLocations(clientSession, tx)
	return nil
}
