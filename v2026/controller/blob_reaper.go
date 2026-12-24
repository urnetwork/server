package controller

// The code-owned reaper of the uploads that users send and MinIO keeps under a
// retention: the feedback log zips under logs/ (FeedbackLogRetention, 7 days)
// and the crash reports under crash/ (model CrashReportSettings.Retention, 30
// days), both in the feedback log bucket.
//
// The bucket's lifecycle rules (ApplyBlobRetention) declare the same expiry,
// but MinIO applies lifecycle rules only from its data scanner, and with the
// scanner off nothing expires (on edge-5 it has been off since 2026-11-17, the
// xops inventory's minio_scanner_off). The reaper does not depend on it: each
// run lists a prefix and removes the objects written longer ago than the
// prefix's retention, in bounded batches. When the scanner runs as well, both
// remove the same objects, and either finding one gone is harmless.
//
// It touches nothing outside the two prefixes. It lists only <prefix>/, skips
// any listed key outside it, and removes through the store's
// server.ReapableBlobStore capability, which refuses a key outside the store's
// own namespace before it sends a request. The stores are the feedback log
// store and the crash report store, whose namespaces are logs and crash.
//
// What each run leaves is exported (blob_reaper_metrics.go) and alerted on by
// the warp repo's grafana/alerting/blob-reaper.yml: an object left past its
// retention by more than a margin, and a reaper that stopped listing.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The prefixes the reaper keeps, which are its metrics' label values. Labels
// come from this list only.
const (
	BlobReapPrefixFeedbackLogs = FeedbackLogKeyPrefix
	BlobReapPrefixCrashReports = model.CrashReportKeyPrefix
)

func blobReapPrefixes() []string {
	return []string{BlobReapPrefixFeedbackLogs, BlobReapPrefixCrashReports}
}

func isBlobReapPrefix(prefix string) bool {
	return slices.Contains(blobReapPrefixes(), prefix)
}

// The bounds of one reaper run, per prefix.
type BlobReapSettings struct {
	// Objects one listing request returns (at most
	// server.MaximumBlobListPageObjects).
	ListPageSize int
	// The most objects one run lists under a prefix. A prefix with more is
	// reaped as far as the run listed, and the run counts as incomplete.
	MaxListedObjects int
	// Keys one removal request names (at most
	// server.MaximumBlobRemoveObjects).
	RemoveBatchSize int
	// The most objects one run removes under a prefix; the rest wait for the
	// next run.
	MaxRemovedObjects int
}

func DefaultBlobReapSettings() *BlobReapSettings {
	return &BlobReapSettings{
		ListPageSize:      1000,
		MaxListedObjects:  200000,
		RemoveBatchSize:   500,
		MaxRemovedObjects: 20000,
	}
}

// One prefix the reaper keeps under a retention.
type BlobReapTarget struct {
	// one of blobReapPrefixes, which must be the store's namespace
	Prefix    string
	Store     server.BlobStore
	Retention time.Duration
}

// The outcomes of a run for one prefix, the runs counter's label values.
const (
	// listed to the end, and every object past the retention removed
	BlobReapOutcomeComplete = "complete"
	// stopped at the listing or removal bound, or a removal failed: objects
	// past the retention may remain
	BlobReapOutcomeIncomplete = "incomplete"
	// the listing failed, or the store cannot remove: nothing is known of
	// what remains
	BlobReapOutcomeFailed = "failed"
)

func blobReapOutcomes() []string {
	return []string{BlobReapOutcomeComplete, BlobReapOutcomeIncomplete, BlobReapOutcomeFailed}
}

// What one run did for one prefix.
type BlobReapResult struct {
	Prefix    string
	Retention time.Duration
	Outcome   string
	// objects listed under the prefix
	Listed int
	// listed objects written before the cutoff
	Expired int
	Removed int
	// listed objects the run left, expired ones that were not removed included
	Remaining int
	// the write time of the oldest object the run left; zero when it left none
	OldestRemaining time.Time
	// whether the listing reached the end of the prefix
	ListedAll bool
	Err       error
}

// The age of the oldest object the run left, at now; 0 when it left none.
func (self *BlobReapResult) OldestRemainingAge(now time.Time) time.Duration {
	if self.OldestRemaining.IsZero() || now.Before(self.OldestRemaining) {
		return 0
	}
	return now.Sub(self.OldestRemaining)
}

// The feedback log and crash report prefixes, with the stores that are on.
// Both are off together, when the vault minio.yml names no
// feedback_log_bucket.
func LoadBlobReapTargets() []*BlobReapTarget {
	targets := []*BlobReapTarget{}
	if store, ok := LoadFeedbackLogStore(); ok {
		targets = append(targets, &BlobReapTarget{
			Prefix:    BlobReapPrefixFeedbackLogs,
			Store:     store,
			Retention: FeedbackLogRetention,
		})
	}
	if store, ok := model.LoadCrashReportStore(); ok {
		targets = append(targets, &BlobReapTarget{
			Prefix:    BlobReapPrefixCrashReports,
			Store:     store,
			Retention: model.DefaultCrashReportSettings().Retention,
		})
	}
	return targets
}

// Reaps each prefix whose store is on, and exports what each run left for
// observationTtl. A prefix whose listing failed keeps its last export, which
// then ages out.
func ReapUploadedBlobs(ctx context.Context, now time.Time, settings *BlobReapSettings, observationTtl time.Duration) []*BlobReapResult {
	results := []*BlobReapResult{}
	for _, target := range LoadBlobReapTargets() {
		result := ReapBlobTarget(ctx, target, now, settings)
		observeBlobReap(result, now, observationTtl)
		results = append(results, result)
	}
	return results
}

// Lists target's prefix page by page and removes the objects written before
// now minus its retention, oldest pages first in key order, batch by batch,
// within the settings' bounds.
func ReapBlobTarget(ctx context.Context, target *BlobReapTarget, now time.Time, settings *BlobReapSettings) *BlobReapResult {
	result := &BlobReapResult{
		Prefix:    target.Prefix,
		Retention: target.Retention,
		Outcome:   BlobReapOutcomeFailed,
	}
	defer func() {
		// the counters' labels come from blobReapPrefixes only
		if isBlobReapPrefix(result.Prefix) {
			blobReapRunsCounter.WithLabelValues(result.Prefix, result.Outcome).Inc()
			if 0 < result.Removed {
				blobReapDeletedObjectsCounter.WithLabelValues(result.Prefix).Add(float64(result.Removed))
			}
		}
		if result.Err != nil || 0 < result.Removed || result.Outcome != BlobReapOutcomeComplete {
			glog.Infof(
				"[blobreap]%s/: %s, listed %d, expired %d, removed %d, left %d (oldest %s), err=%v\n",
				result.Prefix,
				result.Outcome,
				result.Listed,
				result.Expired,
				result.Removed,
				result.Remaining,
				result.OldestRemainingAge(now).Round(time.Second),
				result.Err,
			)
		}
	}()

	if err := checkBlobReapTarget(target, settings); err != nil {
		result.Err = err
		return result
	}
	store, ok := target.Store.(server.ReapableBlobStore)
	if !ok {
		result.Err = fmt.Errorf("the %s store cannot list write times or remove objects", target.Prefix)
		return result
	}
	keyPrefix := target.Prefix + "/"
	cutoff := now.Add(-target.Retention)

	// the expired keys of the batch being gathered, with their write times
	batch := make([]string, 0, settings.RemoveBatchSize)
	batchTimes := make(map[string]time.Time, settings.RemoveBatchSize)
	var removeErrs []error
	keep := func(lastModified time.Time) {
		result.Remaining += 1
		if !lastModified.IsZero() && (result.OldestRemaining.IsZero() || lastModified.Before(result.OldestRemaining)) {
			result.OldestRemaining = lastModified
		}
	}
	removeBatch := func() {
		if len(batch) == 0 {
			return
		}
		removed, err := store.RemoveObjects(ctx, batch)
		if err != nil {
			removeErrs = append(removeErrs, err)
		}
		confirmed := make(map[string]bool, len(removed))
		for _, key := range removed {
			if _, requested := batchTimes[key]; requested && !confirmed[key] {
				confirmed[key] = true
				result.Removed += 1
			}
		}
		for _, key := range batch {
			if !confirmed[key] {
				keep(batchTimes[key])
			}
		}
		batch = batch[:0]
		clear(batchTimes)
	}

	var listErr error
	startAfter := ""
	for {
		if err := ctx.Err(); err != nil {
			listErr = err
			break
		}
		page, more, err := store.ListModifiedPage(ctx, keyPrefix, startAfter, settings.ListPageSize)
		if err != nil {
			listErr = err
			break
		}
		for _, object := range page {
			// a key outside the prefix is never counted or removed
			if !strings.HasPrefix(object.Key, keyPrefix) || len(object.Key) == len(keyPrefix) {
				continue
			}
			result.Listed += 1
			// a missing write time is never taken as old
			if object.LastModified.IsZero() || !object.LastModified.Before(cutoff) {
				keep(object.LastModified)
				continue
			}
			result.Expired += 1
			if settings.MaxRemovedObjects <= result.Removed+len(batch) {
				keep(object.LastModified)
				continue
			}
			batch = append(batch, object.Key)
			batchTimes[object.Key] = object.LastModified
			if len(batch) == settings.RemoveBatchSize {
				removeBatch()
			}
		}
		if len(page) == 0 || !more {
			result.ListedAll = true
			break
		}
		startAfter = page[len(page)-1].Key
		if settings.MaxListedObjects <= result.Listed {
			break
		}
	}
	removeBatch()

	switch {
	case listErr != nil:
		result.Err = errors.Join(append([]error{listErr}, removeErrs...)...)
		result.Outcome = BlobReapOutcomeFailed
	case 0 < len(removeErrs):
		result.Err = errors.Join(removeErrs...)
		result.Outcome = BlobReapOutcomeIncomplete
	case !result.ListedAll || result.Removed < result.Expired:
		result.Outcome = BlobReapOutcomeIncomplete
	default:
		result.Outcome = BlobReapOutcomeComplete
	}
	return result
}

// A target names one of the reaper's prefixes and a store whose namespace is
// that prefix, and the settings bound every request.
func checkBlobReapTarget(target *BlobReapTarget, settings *BlobReapSettings) error {
	switch {
	case !isBlobReapPrefix(target.Prefix):
		return fmt.Errorf("%q is not a prefix the reaper keeps", target.Prefix)
	case target.Store == nil:
		return fmt.Errorf("the %s store is off", target.Prefix)
	case target.Store.Prefix() != target.Prefix:
		return fmt.Errorf("the %s store's namespace is %q", target.Prefix, target.Store.Prefix())
	case target.Retention <= 0:
		return fmt.Errorf("the %s retention %s is not positive", target.Prefix, target.Retention)
	case settings.ListPageSize <= 0 || server.MaximumBlobListPageObjects < settings.ListPageSize:
		return fmt.Errorf("list page size %d is outside 1 to %d", settings.ListPageSize, server.MaximumBlobListPageObjects)
	case settings.RemoveBatchSize <= 0 || server.MaximumBlobRemoveObjects < settings.RemoveBatchSize:
		return fmt.Errorf("remove batch size %d is outside 1 to %d", settings.RemoveBatchSize, server.MaximumBlobRemoveObjects)
	case settings.MaxListedObjects <= 0 || settings.MaxRemovedObjects <= 0:
		return errors.New("the run's listing and removal bounds must be positive")
	}
	return nil
}
