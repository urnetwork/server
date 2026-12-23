// Taskworker retention owns one complete desired rule set per remote bucket.
package controller

import (
	"context"
	"sync"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/stats"
)

// ApplyBlobRetention joins stats, client-key evidence history and feedback rules
// before any lifecycle write. Concurrent workers with the same configuration
// therefore write the same full desired set, even if their bucket reads overlap.
// Retention remains best-effort and local reapers retain the caller's lifetime
// context. MinIO applies these rules only from its data scanner; the feedback
// logs' and crash reports' expiry is also enforced by the upload reaper
// (blob_reaper.go), which does not depend on it.
func ApplyBlobRetention(ctx context.Context) {
	streamStore, _ := server.LoadBlobStore()
	feedbackStore, _ := LoadFeedbackLogStore()
	crashReportStore, _ := model.LoadCrashReportStore()
	applyBlobRetention(ctx, streamStore, feedbackStore, crashReportStore)
}

// Distinct targets proceed independently and every operation joins before
// return. This coordinates these code-owned rules, not external bucket writers.
func applyBlobRetention(ctx context.Context, streamStore, feedbackStore, crashReportStore server.BlobStore) {
	var streamRules, feedbackRules []server.BlobLifecycleRule
	if streamStore != nil {
		env, _ := server.Env()
		streamRules = stats.StreamLifecycleRules(streamStore, env)
		// st evidence is published to the same store (server.LoadBlobStore)
		streamRules = append(streamRules, stClientKeyEvidenceHistoryLifecycleRules(streamStore)...)
		// so are the extender seed bundle's claimed sequences
		// (extender_seed_store.go)
		streamRules = append(streamRules, extenderSeedHistoryLifecycleRules(streamStore)...)
		// and the settlement v2 usage checkpoints (st_ledger_v2_epoch_read.go)
		streamRules = append(streamRules, stLedgerV2UsageCheckpointLifecycleRules(streamStore)...)
		// and the validators' attempt objects (st_attempt_object_retention.go)
		streamRules = append(streamRules, stAttemptObjectLifecycleRules(streamStore)...)
	}
	if feedbackStore != nil {
		feedbackRules = feedbackLogLifecycleRules(feedbackStore)
	}
	// the crash reports are in the feedback log bucket (model
	// LoadCrashReportStore), under a prefix of their own
	if crashReportStore != nil {
		crashReportRules := model.CrashReportLifecycleRules(crashReportStore, model.DefaultCrashReportSettings())
		if feedbackStore == nil {
			feedbackStore = crashReportStore
		}
		feedbackRules = append(feedbackRules, crashReportRules...)
	}
	if server.BlobStoresShareLifecycle(streamStore, feedbackStore) {
		streamRules = append(streamRules, feedbackRules...)
		feedbackStore = nil
	}
	var workers sync.WaitGroup
	for _, target := range []struct {
		store server.BlobStore
		rules []server.BlobLifecycleRule
	}{
		{store: streamStore, rules: streamRules},
		{store: feedbackStore, rules: feedbackRules},
	} {
		if target.store == nil || len(target.rules) == 0 {
			continue
		}
		workers.Add(1)
		go server.HandleError(func() {
			defer workers.Done()
			if err := target.store.SetLifecycle(ctx, target.rules); err != nil {
				connect.DefaultLogger().Infof("[blob]retention apply %s/%s: %v (not enforced by this process)", target.store.Authority(), target.store.Bucket(), err)
				return
			}
			connect.DefaultLogger().Infof("[blob]retention set for %d prefixes -> %s/%s", len(target.rules), target.store.Authority(), target.store.Bucket())
		})
	}
	workers.Wait()
}
